package main

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// authority is px's CA plus the one key every leaf cert shares.
type authority struct {
	cert    *x509.Certificate
	key     crypto.Signer
	leafKey *ecdsa.PrivateKey
	mu      sync.Mutex
	leaves  map[string]*tls.Certificate
}

func caDir() string { return filepath.Join(home(), "ca") }

// loadCA reads the CA, creating it on first use.
// lockCA takes the CA folder's flock: two commands may create or import the
// CA at once, and a reader between the key and the cert would see a mismatch.
func lockCA() (*os.File, error) {
	dir := caDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lf, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		lf.Close()
		return nil, err
	}
	return lf, nil
}

func loadCA() (*authority, error) {
	lf, err := lockCA()
	if err != nil {
		return nil, err
	}
	defer lf.Close()
	dir := caDir()
	if _, err := os.Stat(filepath.Join(dir, "ca.crt")); errors.Is(err, os.ErrNotExist) {
		if err := createCA(dir); err != nil {
			return nil, err
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "leaf.key")); errors.Is(err, os.ErrNotExist) {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		if err := writeKey(filepath.Join(dir, "leaf.key"), k); err != nil {
			return nil, err
		}
	}
	cert, key, err := readPair(filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key"))
	if err != nil {
		return nil, err
	}
	lk, err := readKey(filepath.Join(dir, "leaf.key"))
	if err != nil {
		return nil, err
	}
	ek, ok := lk.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s is not an ECDSA key", filepath.Join(dir, "leaf.key"))
	}
	return &authority{cert: cert, key: key, leafKey: ek, leaves: map[string]*tls.Certificate{}}, nil
}

func createCA(dir string) error {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: "px CA", Organization: []string{"px"}},
		NotBefore:             now.Add(-24 * time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		return err
	}
	if err := writeKey(filepath.Join(dir, "ca.key"), k); err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644)
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}

// writeFile writes through a temp file and a rename, so readers never see half a file.
func writeFile(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeKey(path string, k crypto.Signer) error {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return err
	}
	return writeFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600)
}

func readKey(path string) (crypto.Signer, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, fmt.Errorf("%s holds no PEM key", path)
	}
	var k any
	if k, err = x509.ParsePKCS8PrivateKey(blk.Bytes); err != nil {
		if k, err = x509.ParseECPrivateKey(blk.Bytes); err != nil {
			if k, err = x509.ParsePKCS1PrivateKey(blk.Bytes); err != nil {
				return nil, fmt.Errorf("%s: unsupported key", path)
			}
		}
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("%s: unsupported key", path)
	}
	return s, nil
}

// readPair reads a CA cert and its key, checking that they belong together.
func readPair(certPath, keyPath string) (*x509.Certificate, crypto.Signer, error) {
	b, err := os.ReadFile(certPath)
	if err != nil {
		return nil, nil, err
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, nil, fmt.Errorf("%s holds no PEM certificate", certPath)
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return nil, nil, err
	}
	key, err := readKey(keyPath)
	if err != nil {
		return nil, nil, err
	}
	pub, ok := key.Public().(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !pub.Equal(cert.PublicKey) {
		return nil, nil, fmt.Errorf("%s does not match %s", keyPath, certPath)
	}
	if !cert.IsCA {
		return nil, nil, fmt.Errorf("%s is not a CA certificate", certPath)
	}
	return cert, key, nil
}

// leaf returns a cert for name (a host or an IP), cached in memory.
func (a *authority) leaf(name string) (*tls.Certificate, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c := a.leaves[name]; c != nil {
		return c, nil
	}
	nb := time.Now().Add(-24 * time.Hour)
	na := nb.Add(397 * 24 * time.Hour)
	if na.After(a.cert.NotAfter) {
		na = a.cert.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    nb,
		NotAfter:     na,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(name); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{name}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &a.leafKey.PublicKey, a.key)
	if err != nil {
		return nil, err
	}
	c := &tls.Certificate{Certificate: [][]byte{der, a.cert.Raw}, PrivateKey: a.leafKey}
	if len(a.leaves) >= 10000 { // names come from clients' SNI: a scan could grow it forever
		a.leaves = map[string]*tls.Certificate{}
	}
	a.leaves[name] = c
	return c, nil
}

// spki is the hash Chrome's --ignore-certificate-errors-spki-list takes.
func (a *authority) spki() string {
	der, _ := x509.MarshalPKIXPublicKey(&a.leafKey.PublicKey)
	sum := sha256.Sum256(der)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// shq quotes s for a POSIX shell when it needs it.
func shq(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-:=@,+%", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

const caHelp = `px ca [--import CERT KEY]

Prints the CA path, the leaf SPKI hash (for Chrome's
--ignore-certificate-errors-spki-list), the macOS command that trusts the CA,
and the command that removes it with its trust. It runs neither.
The first command that needs the CA creates it (common name "px CA").

Flags:
  --import CERT KEY   use another CA cert and key; checks that the key matches
                      and the cert is a CA; applies from the next px start
  -i NAME             accepted, unused: the CA is shared by all instances

Examples:
  px ca
  px ca --import ~/burp.crt ~/burp.key
  open -na 'Google Chrome' --args --user-data-dir=/tmp/px-chrome --ignore-certificate-errors-spki-list="$(px ca | sed -n 's/^spki: //p')"
`

func setupCA(fs *flag.FlagSet) func([]string) error {
	imp := fs.Bool("import", false, "")
	return func(args []string) error {
		if *imp {
			if len(args) != 2 {
				return usage("--import takes CERT and KEY: px ca --import ca.crt ca.key")
			}
			cert, key, err := readPair(args[0], args[1])
			if err != nil {
				return usage("%v", err)
			}
			lf, err := lockCA()
			if err != nil {
				return err
			}
			err = writeKey(filepath.Join(caDir(), "ca.key"), key)
			if err == nil {
				err = writeFile(filepath.Join(caDir(), "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0644)
			}
			lf.Close() // loadCA below takes the lock again
			if err != nil {
				return err
			}
			note("imported %q; it applies from the next px start", cert.Subject.CommonName)
		} else if len(args) > 0 {
			return usage("px ca takes no arguments")
		}
		a, err := loadCA()
		if err != nil {
			return err
		}
		crt := filepath.Join(caDir(), "ca.crt")
		sum := sha256.Sum256(a.cert.Raw)
		stdout.budget = 0
		stdout.printf("ca: %s\n", crt)
		stdout.printf("spki: %s\n", a.spki())
		stdout.printf("trust: security add-trusted-cert -r trustRoot -p ssl -k ~/Library/Keychains/login.keychain-db %s\n", shq(crt))
		stdout.printf("remove: security delete-certificate -t -Z %X ~/Library/Keychains/login.keychain-db\n", sum)
		return nil
	}
}
