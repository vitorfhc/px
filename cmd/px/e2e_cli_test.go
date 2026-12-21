//go:build e2e

package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func (p *pxi) sh(script string, env ...string) (string, error) {
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(p.env(), "PATH="+filepath.Dir(pxBin)+":"+os.Getenv("PATH"))
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestEnvRoutesTools(t *testing.T) {
	p := startPx(t)
	seen := make(chan string, 10)
	s := lanServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.URL.Path
		io.WriteString(w, "hello "+r.URL.Path)
	}))
	tools := map[string]string{
		"curl":   `curl -sS ` + s.URL + `/curl`,
		"node":   `node -e "fetch('` + s.URL + `/node').then(r => r.text()).then(console.log)"`,
		"python": `python3 -c "import requests; print(requests.get('` + s.URL + `/python').text)"`,
	}
	for tool, run := range tools {
		out, err := p.sh(`eval "$(px env --label `+tool+`)" && `+run, "PX_TARGET=")
		if err != nil || !strings.Contains(out, "hello /"+tool) {
			t.Errorf("%s: %v\n%s", tool, err, out)
			continue
		}
		<-seen
	}
	p.lastID()
	for tool := range tools {
		ls := p.pxOK("ls", "--label", tool)
		if strings.Count(ls, "\n") != 1 || !strings.Contains(ls, "/"+tool) {
			t.Errorf("%s not recorded with its label:\n%s", tool, ls)
		}
	}

	// Without --label, px env picks a random adjective_noun and says so on stderr.
	out, err := p.sh(`eval "$(px env)" && curl -sS `+s.URL+`/random && echo " label=$PX_LABEL"`, "PX_TARGET=")
	m := regexp.MustCompile(` label=([a-z]+_[a-z]+)\n`).FindStringSubmatch(out)
	if err != nil || m == nil || !strings.Contains(out, "hello /random") ||
		!strings.Contains(out, "px: label "+m[1]+", picked at random: pass --label "+m[1]+" to keep it\n") {
		t.Errorf("px env without --label: %v\n%s", err, out)
	} else {
		<-seen
		p.lastID()
		if ls := p.pxOK("ls", "--label", m[1]); !strings.Contains(ls, "/random") {
			t.Errorf("not recorded with the random label %s:\n%s", m[1], ls)
		}
	}
	// It keeps a PX_LABEL already set, and picks nothing.
	if out, err := p.sh(`eval "$(px env)" && echo "label=$PX_LABEL"`, "PX_TARGET=", "PX_LABEL=keep"); err != nil || !strings.HasSuffix(out, "\nlabel=keep\n") || strings.Contains(out, "random") {
		t.Errorf("px env with PX_LABEL=keep: %v %q", err, out)
	}

	// It names the target as the proxy username and exports PX_TARGET.
	if out, err := p.sh(`px env --label me`, "PX_TARGET="); err != nil || !strings.Contains(out, fmt.Sprintf("export https_proxy=http://t:me@127.0.0.1:%d\n", p.port)) ||
		!strings.Contains(out, "export PX_TARGET=t\n") || !strings.Contains(out, "px: target t\n") {
		t.Errorf("px env lines: %v\n%s", err, out)
	}

	// A failed px env stops the && chain.
	out, _ = p.sh(`eval "$(px env --label t -t nosuch)" && echo RAN`)
	if strings.Contains(out, "RAN") {
		t.Errorf("curl ran after px env failed: %s", out)
	}
	if out, _ := p.sh(`px env -t nosuch --label t 2>/dev/null`); out != "false\n" {
		t.Errorf("px env on error printed %q", out)
	}
}

func TestCurlReplay(t *testing.T) {
	p := startPx(t)
	got := make(chan echoed, 10)
	s := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- echoed{r.Method, r.RequestURI, r.Proto, r.Host, r.Header.Clone(), string(b)}
		http.SetCookie(w, &http.Cookie{Name: "rot", Value: "v" + strconv.Itoa(len(got))})
	}), true)
	same := func(a, b echoed) bool {
		for _, e := range []*echoed{&a, &b} {
			e.Header.Del("Accept-Encoding")
		}
		ah, _ := json.Marshal(a.Header)
		bh, _ := json.Marshal(b.Header)
		return a.Method == b.Method && a.URI == b.URI && a.Body == b.Body && string(ah) == string(bh) && a.Proto == b.Proto
	}
	cases := []struct {
		name, method, body, host string
	}{
		{"json", "PUT", `{"a":"it's"}`, ""},
		{"multipart", "POST", "--x\r\nContent-Disposition: form-data; name=\"f\"\r\n\r\nv\r\n--x--\r\n", ""},
		{"get", "GET", "", ""},
		{"vhost", "GET", "", "vhost.test"}, // replays to the server dialed, with the same Host
	}
	for _, c := range cases {
		var body io.Reader
		if c.body != "" {
			body = strings.NewReader(c.body)
		}
		req, _ := http.NewRequest(c.method, s.URL+"/r/"+c.name+"?q=a%20b&x=1", body)
		req.Header.Set("X-Custom", `quote ' and "`)
		req.Header.Set("Cookie", "a=1; b=2")
		if c.body != "" {
			req.Header.Set("Content-Type", "application/x-test")
		}
		if c.host != "" {
			req.Host = c.host
		}
		resp, err := p.client("a", true).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		orig := <-got
		id := p.lastID()
		cmdline := p.pxOK("curl", id)
		if c.name == "multipart" && !strings.Contains(cmdline, "exports/"+id+".body") {
			t.Errorf("multipart body not exported: %s", cmdline)
		}
		if out, err := p.sh(strings.TrimSpace(cmdline) + " -s -o /dev/null"); err != nil {
			t.Fatalf("%s: %v %s\n%s", c.name, err, out, cmdline)
		}
		select {
		case rep := <-got:
			if !same(orig, rep) || rep.Host != orig.Host {
				t.Errorf("%s: replay differs\norig %+v\nrep  %+v\n%s", c.name, orig, rep, cmdline)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the replay never reached the server\n%s", c.name, cmdline)
		}
		direct := p.pxOK("curl", id, "--direct")
		if strings.Contains(direct, " -x ") {
			t.Errorf("--direct kept the proxy: %s", direct)
		}
	}

	// --config: the recorded cookies go out, and a cookie the server sets
	// reaches the next replay through the jar.
	cfg := filepath.Join(t.TempDir(), "r.curlrc")
	cmdline := p.pxOK("curl", "1", "--config", cfg)
	if !strings.HasPrefix(cmdline, "curl -K ") {
		t.Fatalf("--config printed %s", cmdline)
	}
	for i := 0; i < 2; i++ {
		if out, err := p.sh(strings.TrimSpace(cmdline) + " -s -o /dev/null"); err != nil {
			t.Fatalf("config replay: %v %s", err, out)
		}
		rep := <-got
		cookies := strings.Split(rep.Header.Get("Cookie"), "; ")
		sort.Strings(cookies)
		want := "a=1 b=2"
		if i == 1 {
			want = "a=1 b=2 rot=v" // the value the first replay set
		}
		if j := strings.Join(cookies, " "); !strings.HasPrefix(j, want) {
			t.Errorf("replay %d cookies %q, want %q", i, j, want)
		}
	}
}

func TestStartStopPs(t *testing.T) {
	home := newHome(t)
	p := &pxi{t: t, home: home, name: "acme"}
	port := freePort(t)
	out := p.pxOK("start", "--port", strconv.Itoa(port), "--no-mirror")
	if !strings.HasPrefix(out, fmt.Sprintf("px on 127.0.0.1:%d, pid ", port)) || !strings.Contains(out, "targets: none yet: px target add NAME") ||
		!strings.Contains(out, `eval "$(px env -t NAME --label me)"`) {
		t.Errorf("start printed:\n%s", out)
	}
	defer p.px("stop")
	p.pxOK("target", "add", "acme")
	// Joining says the running daemon's mirror state, and which flags wait for its next start.
	again, errs, _ := p.px("start", "--port", "1")
	if strings.Split(again, "\n")[0] != strings.Split(out, "\n")[0] || !strings.Contains(again, "mirror: off") ||
		!strings.Contains(again, "targets: acme\n") || !strings.Contains(again, `eval "$(px env -t acme --label me)"`) ||
		!strings.Contains(errs, "apply when it next starts") {
		t.Errorf("second start printed:\n%s%s", again, errs)
	}
	ps := p.pxOK("ps")
	if !strings.HasPrefix(ps, fmt.Sprintf("px running on 127.0.0.1:%d, pid ", port)) || !strings.Contains(ps, "\nacme  0  ") {
		t.Errorf("ps:\n%s", ps)
	}
	// --follow returns.
	start := time.Now()
	_, errs, code := p.px("ls", "--follow", "2s")
	if code != 0 || time.Since(start) > 4*time.Second || !strings.Contains(errs, "0 matches in 2s") {
		t.Errorf("--follow 2s: %d %v %s", code, time.Since(start), errs)
	}
	if _, errs, code := p.px("stop", "acme"); code != 2 || !strings.Contains(errs, "px stop takes no arguments") {
		t.Errorf("stop NAME: %d %s", code, errs)
	}
	if out := p.pxOK("stop"); !strings.HasPrefix(out, "stopped px") {
		t.Errorf("stop: %s", out)
	}
	if ps := p.pxOK("ps"); !strings.HasPrefix(ps, "px stopped") || !strings.Contains(ps, "\nacme  ") {
		t.Errorf("ps after stop:\n%s", ps)
	}
	// Two agents starting it at once both join the one daemon.
	var wg sync.WaitGroup
	outs, codes := make([]string, 2), make([]int, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outs[i], _, codes[i] = p.px("start", "--port", strconv.Itoa(port))
		}()
	}
	wg.Wait()
	if codes[0] != 0 || codes[1] != 0 || strings.Split(outs[0], "\n")[0] != strings.Split(outs[1], "\n")[0] {
		t.Errorf("concurrent starts: exit %v\n%s\n%s", codes, outs[0], outs[1])
	}
	p.pxOK("stop")
	// The port in use: exit 2 with the fix.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, errs, code = p.px("start", "--port", strconv.Itoa(port))
	if code != 2 || !strings.Contains(errs, fmt.Sprintf("port %d is in use: px ps, or px start --port N", port)) {
		t.Errorf("start on a busy port: %d %s", code, errs)
	}
}

// The folders of the px that ran one daemon per instance become targets,
// traffic kept; one whose old daemon still runs blocks the move.
func TestMigrateInstances(t *testing.T) {
	p := startPx(t, "--no-mirror")
	s := tlsServer(t, http.HandlerFunc(echoHandler), true)
	resp, err := p.client("old", true).Get(s.URL + "/kept")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	p.lastID()
	p.stop()
	// Make the home look like the old layout: instances/acme with instance.json and a lock.
	inst := filepath.Join(p.home, "instances", "acme")
	if err := os.MkdirAll(filepath.Dir(inst), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(p.home, "targets", "t"), inst); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(inst, "target.json"))
	os.WriteFile(filepath.Join(inst, "instance.json"), []byte(`{"port": 8091, "mirror": "/tmp/acme-mirror"}`), 0600)
	lock, err := os.OpenFile(filepath.Join(inst, "lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
	// An old prune holds the lock with the file emptied: no pid to kill.
	if _, errs, code := p.px("serve", "--port", strconv.Itoa(p.port)); code != 2 || !strings.Contains(errs, "an old px prune is working on instance acme: px start when it ends") {
		t.Errorf("serve with an old prune running: %d %s", code, errs)
	}
	lock.WriteString("4242\n")
	if _, errs, code := p.px("serve", "--port", strconv.Itoa(p.port)); code != 2 || !strings.Contains(errs, "an old px instance acme is running (pid 4242): kill 4242, then px start") {
		t.Errorf("serve with an old instance running: %d %s", code, errs)
	}
	lock.Close()
	p.name = "acme"
	p.serve("--no-mirror")
	if _, err := os.Stat(filepath.Join(p.home, "instances")); !os.IsNotExist(err) {
		t.Errorf("instances/ is still there: %v", err)
	}
	b, _ := os.ReadFile(filepath.Join(p.home, "targets", "acme", "target.json"))
	if !strings.Contains(string(b), `"mirror": "/tmp/acme-mirror"`) {
		t.Errorf("target.json: %s", b)
	}
	for _, f := range []string{"instance.json", "lock"} {
		if _, err := os.Stat(filepath.Join(p.home, "targets", "acme", f)); !os.IsNotExist(err) {
			t.Errorf("%s is left in the target: %v", f, err)
		}
	}
	if ls := p.pxOK("ls", "-t", "acme"); !strings.Contains(ls, "/kept") || !strings.Contains(ls, "  old  ") {
		t.Errorf("the old traffic:\n%s", ls)
	}
	resp, err = p.client("new", true).Get(s.URL + "/after")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	p.lastID()
	if ls := p.pxOK("ls"); strings.Count(ls, "\n") != 2 {
		t.Errorf("acme after the move:\n%s", ls)
	}

	// A target that can't open doesn't stop px: its requests get 502.
	p.stop()
	broken := filepath.Join(p.home, "targets", "broken")
	os.MkdirAll(broken, 0700)
	os.WriteFile(filepath.Join(broken, "target.json"), []byte("{"), 0600)
	p.serve("--no-mirror")
	bad := &pxi{t: t, home: p.home, name: "broken", port: p.port}
	if _, err := bad.client("me", true).Get(s.URL + "/x"); err == nil || !strings.Contains(err.Error(), "px can't open target broken") {
		t.Errorf("a request to the broken target: %v", err)
	}
	if _, errs, code := p.px("target", "add", "broken"); code == 0 || !strings.Contains(errs, "target.json") {
		t.Errorf("target add over a broken target.json: %d %s", code, errs)
	}
	if b, _ := os.ReadFile(filepath.Join(broken, "target.json")); string(b) != "{" {
		t.Errorf("target add rewrote the broken target.json: %q", b)
	}
	resp, err = p.client("again", true).Get(s.URL + "/again")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestFollowAndLimits(t *testing.T) {
	p := startPx(t, "--no-mirror")
	s := tlsServer(t, http.HandlerFunc(echoHandler), true)
	c := p.client("a", true)
	get := func(path string) {
		resp, err := c.Get(s.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	for i := 0; i < 25; i++ {
		get("/n" + strconv.Itoa(i))
	}
	p.lastID()
	out, errs, _ := p.px("ls")
	if strings.Count(out, "\n") != 20 || !strings.Contains(errs, "20 shown (newest first). More: --before-id 6") {
		t.Errorf("ls default:\n%s%s", out, errs)
	}
	if h, _, _ := p.px("hosts"); !strings.HasPrefix(h, "25  ") {
		t.Errorf("hosts: %s", h)
	}
	// Note the newest id, then a request, then follow from that id.
	newest := strings.TrimSpace(p.pxOK("ls", "--ids", "--limit", "1"))
	get("/after")
	f, _, _ := p.px("ls", "--after-id", newest, "--follow", "5s", "--limit", "1")
	if !strings.Contains(f, "/after") {
		t.Errorf("--follow after id: %q", f)
	}
	done := make(chan string)
	go func() {
		out, _, _ := p.px("ls", "--follow", "5s", "--limit", "1", "--path", "late")
		done <- out
	}()
	time.Sleep(500 * time.Millisecond)
	get("/late")
	if out := <-done; !strings.Contains(out, "/late") {
		t.Errorf("--follow saw %q", out)
	}
}

// Every command's help has examples, lists its flags, and fits its limit.
func TestHelp(t *testing.T) {
	p := &pxi{t: t, home: newHome(t)}
	main, _, _ := p.px("--help")
	if n := strings.Count(main, "\n"); n > 60 || !strings.Contains(main, "CONNECT tunnel failed, response 407") ||
		!strings.HasPrefix(strings.Split(main, "Commands")[0][strings.Index(main, "\n  -t"):], "\n  -t NAME") {
		t.Errorf("px --help: %d lines\n%s", n, main)
	}
	for _, c := range commands {
		if c.name == "fmt" || c.help == "" {
			continue
		}
		if !strings.Contains(main, "\n  "+c.name+" ") {
			t.Errorf("px --help lacks %s", c.name)
		}
		h, _, code := p.px(c.name, "--help")
		if code != 0 || strings.Count(h, "\n") > 30 || !strings.Contains(h, "Examples:") {
			t.Errorf("px %s --help: exit %d, %d lines", c.name, code, strings.Count(h, "\n"))
		}
		if ex := h[strings.Index(h, "Examples:")+1:]; strings.Count(ex, "\n  px")+strings.Count(ex, "\n  eval")+strings.Count(ex, "\n  id=")+strings.Count(ex, "\n  open")+strings.Count(ex, "\n  PX_") < 3 {
			t.Errorf("px %s --help has fewer than 3 examples", c.name)
		}
		fs := flag.NewFlagSet(c.name, flag.ContinueOnError)
		fs.String("t", "", "")
		c.setup(fs)
		fs.VisitAll(func(f *flag.Flag) {
			// px start, serve, stop, ui and autostart act on px itself, every target with it.
			if f.Name == "t" && (c.name == "start" || c.name == "serve" || c.name == "stop" || c.name == "ui" || c.name == "autostart" || c.name == "update") {
				return
			}
			if !strings.Contains(h, "-"+f.Name) {
				t.Errorf("px %s --help doesn't list -%s", c.name, f.Name)
			}
		})
	}
}

func TestCAImport(t *testing.T) {
	p := &pxi{t: t, home: newHome(t), name: "t", port: freePort(t)}
	p.pxOK("target", "add", "t")
	dir := t.TempDir()
	write := func(name, typ string, der []byte) string {
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	newCert := func(name string, ca bool) (string, string) {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
			IsCA: ca, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		return write(name+".crt", "CERTIFICATE", der), write(name+".key", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key))
	}
	caCrt, caKey := newCert("imported CA", true)
	leafCrt, leafKey := newCert("not a CA", false)
	if _, errs, code := p.px("ca", "--import", caCrt, leafKey); code != 2 || !strings.Contains(errs, "does not match") {
		t.Errorf("a key that doesn't match: exit %d %s", code, errs)
	}
	if _, errs, code := p.px("ca", "--import", leafCrt, leafKey); code != 2 || !strings.Contains(errs, "is not a CA") {
		t.Errorf("a cert that isn't a CA: exit %d %s", code, errs)
	}
	out, errs, code := p.px("ca", "--import", caCrt, caKey)
	if code != 0 || !strings.Contains(errs, `imported "imported CA"; it applies from the next px start`) || !strings.Contains(out, "spki: ") {
		t.Fatalf("ca --import: exit %d\n%s%s", code, out, errs)
	}

	// px now signs with the imported CA: a client that trusts only it gets through.
	p.serve()
	srv := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hi") }), true)
	b, _ := os.ReadFile(caCrt)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(b)
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(p.proxyURL("ca")), TLSClientConfig: &tls.Config{RootCAs: pool}}}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if issuer := resp.TLS.PeerCertificates[0].Issuer.CommonName; issuer != "imported CA" {
		t.Fatalf("leaf issued by %q", issuer)
	}
}

// TestManyHosts: a host regex matching more hosts than SQLite takes
// parameters, as after vhost or subdomain brute forcing.
func TestManyHosts(t *testing.T) {
	p := startPx(t, "--no-mirror")
	p.stop()
	db, err := openWrite(filepath.Join(p.home, "targets", "t"))
	if err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	for i := 1; i <= 40000; i++ {
		if _, err := tx.Exec(`INSERT INTO requests(id,seq,start_ms,label,proto,scheme,host,port,method,path,state)
			VALUES(?,?,?,'a','h1','https',?,443,'GET','/','done')`, i, i, i, fmt.Sprintf("h%05d.acme.test", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	db.Close()
	p.serve()
	for args, want := range map[string]string{"ls --host h\\d+\\.acme\\.test": "h40000", "ls --not-host h0.*": "h40000", "hosts --host h.*": "h00001"} {
		out := p.pxOK(append(strings.Fields(args), "--limit", "1")...)
		if strings.Count(out, "\n") != 1 || !strings.Contains(out, want+".acme.test") {
			t.Errorf("px %s: %q", args, out)
		}
	}
}
