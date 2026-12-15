//go:build e2e

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestUI(t *testing.T) {
	srv := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/bad") {
			w.WriteHeader(500)
		}
		io.WriteString(w, `{"path":"`+r.URL.Path+`"}`)
	}), true)
	p := startPx(t)
	c := p.client("me", true)
	for _, path := range []string{"/ok", "/bad"} {
		resp, err := c.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	p.lastID()
	port := freePort(t)
	p.pxOK("ui", "--port", fmt.Sprint(port))
	t.Cleanup(func() { p.px("ui", "stop") })
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	get := func(path string) map[string]any {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		json.NewDecoder(resp.Body).Decode(&m)
		return m
	}
	if rows := get("/api/requests?target=t")["rows"].([]any); len(rows) != 2 {
		t.Fatalf("want 2 rows, got %d", len(rows))
	}
	// The same filter twice: the regex function is memoized and the new connection must see it.
	for i := 0; i < 2; i++ {
		rows := get("/api/requests?target=t&status=5..&q=BAD")["rows"].([]any)
		if len(rows) != 1 || rows[0].(map[string]any)["path"] != "/bad" {
			t.Fatalf("5xx filter: %v", rows)
		}
	}
	id := get("/api/requests?target=t&limit=1")["rows"].([]any)[0].(map[string]any)["id"]
	d := get(fmt.Sprintf("/api/requests/%v?target=t", id))
	if body := d["resp"].(map[string]any)["body"].(map[string]any)["text"]; !strings.Contains(fmt.Sprint(body), `"path"`) {
		t.Fatalf("detail body: %v", body)
	}
	if rows := get(fmt.Sprintf("/api/requests?target=t&after_id=%v", id))["rows"].([]any); len(rows) != 0 {
		t.Fatalf("after newest id: %v", rows)
	}
	resp, err := http.Post(base+"/api/requests", "text/plain", nil)
	if err != nil || resp.StatusCode != 405 {
		t.Fatalf("POST: %v %v", resp, err)
	}
	req, _ := http.NewRequest("GET", base+"/", nil)
	req.Host = "evil.example"
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 400 {
		t.Fatalf("bad Host: %v %v", resp, err)
	}
}
