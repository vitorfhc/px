//go:build e2e

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUI(t *testing.T) {
	srv := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/bad") {
			w.WriteHeader(500)
		}
		if r.URL.Path == "/big" {
			io.WriteString(w, strings.Repeat("x", 2<<20))
			return
		}
		io.WriteString(w, `{"path":"`+r.URL.Path+`"}`)
	}), true)
	p := startPx(t)
	c := p.client("me", true)
	for _, path := range []string{"/ok", "/bad", "/big"} {
		resp, err := c.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	p.lastID()
	port := freePort(t)
	// A token from before the header: it went out in a cookie, so it is replaced once.
	os.WriteFile(filepath.Join(p.home, "ui.json"), []byte(fmt.Sprintf(`{"port":%d,"token":"legacy"}`, port)), 0600)
	out := p.pxOK("ui", "--port", fmt.Sprint(port))
	t.Cleanup(func() { p.px("ui", "stop") })
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	readCfg := func() (cfg uiCfg) {
		b, _ := os.ReadFile(filepath.Join(p.home, "ui.json"))
		json.Unmarshal(b, &cfg)
		return cfg
	}
	cfg := readCfg()
	if cfg.Token == "" || cfg.Token == "legacy" || cfg.Auth != "header" || !strings.Contains(out, base+"/?token="+cfg.Token) {
		t.Fatalf("token not rotated: %+v, px ui printed %q", cfg, out)
	}
	p.pxOK("ui", "stop")
	p.pxOK("ui", "--port", fmt.Sprint(port))
	if c := readCfg(); c.Token != cfg.Token {
		t.Fatalf("the token changed on restart: %+v", c)
	}
	if resp, err := http.Get(base + "/api/requests?target=t"); err != nil || resp.StatusCode != 401 {
		t.Fatalf("no token: %v %v", resp, err)
	}
	get := func(path string) map[string]any {
		req, _ := http.NewRequest("GET", base+path, nil)
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		json.NewDecoder(resp.Body).Decode(&m)
		return m
	}
	if rows := get("/api/requests?target=t")["rows"].([]any); len(rows) != 3 {
		t.Fatalf("want 2 rows, got %d", len(rows))
	}
	// The page link loads the page and sets no cookie: cookies ignore the
	// port, so every server on 127.0.0.1 would get it. The page keeps the
	// token in localStorage and sends it in a header.
	nr := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if resp, err := nr.Get(base + "/?token=" + cfg.Token); err != nil || resp.StatusCode != 200 || len(resp.Cookies()) != 0 {
		t.Fatalf("token link: %v %v", resp, err)
	}
	// The old cookie no longer works, and is cleared.
	req, _ := http.NewRequest("GET", base+"/api/targets", nil)
	req.AddCookie(&http.Cookie{Name: "px_ui", Value: cfg.Token})
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 401 || len(resp.Cookies()) != 1 || resp.Cookies()[0].MaxAge >= 0 {
		t.Fatalf("old cookie: %v %v", resp, err)
	}
	// A body over 1 MB is cut, and its size is the wire size.
	big := get("/api/requests?target=t&path=/big")["rows"].([]any)[0].(map[string]any)["id"]
	if bd := get(fmt.Sprintf("/api/requests/%v?target=t", big))["resp"].(map[string]any)["body"].(map[string]any); bd["truncated"] != true || bd["size"].(float64) < 2<<20 || len(bd["text"].(string)) != 1<<20 {
		t.Fatalf("big body: truncated=%v size=%v len=%d", bd["truncated"], bd["size"], len(bd["text"].(string)))
	}
	// ids with a filter returns only the matches.
	bad := get("/api/requests?target=t&path=/bad")["rows"].([]any)[0].(map[string]any)["id"]
	if r := get(fmt.Sprintf("/api/requests?target=t&status=5..&ids=%v,%v", big, bad))["rows"].([]any); len(r) != 1 {
		t.Fatalf("ids with filter: %v", r)
	}
	// The same filter twice: the regex function is memoized and the new connection must see it.
	for i := 0; i < 2; i++ {
		rows := get("/api/requests?target=t&status=5..&q=BAD")["rows"].([]any)
		if len(rows) != 1 || rows[0].(map[string]any)["path"] != "/bad" {
			t.Fatalf("5xx filter: %v", rows)
		}
	}
	id := get("/api/requests?target=t&path=/bad")["rows"].([]any)[0].(map[string]any)["id"]
	d := get(fmt.Sprintf("/api/requests/%v?target=t", id))
	if d["row"].(map[string]any)["path"] != "/bad" {
		t.Fatalf("detail row: %v", d["row"])
	}
	if body := d["resp"].(map[string]any)["body"].(map[string]any)["text"]; !strings.Contains(fmt.Sprint(body), `"path"`) {
		t.Fatalf("detail body: %v", body)
	}
	if rows := get(fmt.Sprintf("/api/requests?target=t&after_id=%v", big))["rows"].([]any); len(rows) != 0 {
		t.Fatalf("after newest id: %v", rows)
	}
	resp, err := http.Post(base+"/api/requests?token="+cfg.Token, "text/plain", nil)
	if err != nil || resp.StatusCode != 405 {
		t.Fatalf("POST: %v %v", resp, err)
	}
	req, _ = http.NewRequest("GET", base+"/", nil)
	req.Host = "evil.example"
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 400 {
		t.Fatalf("bad Host: %v %v", resp, err)
	}
}
