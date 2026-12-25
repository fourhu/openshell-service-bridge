//go:build integration

package main

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const document = `<!doctype html><!-- <img src="/comment"> --><BASE HREF="/"><link rel=stylesheet href='/style.css?theme=dark#main'><form action=/login><button formaction="/save">go</button></form><script src="/_next/main.js"></script><script>fetch("/api"); const s = '<img src="/literal">'</script><style>url("/css")</style><textarea><a href="/text"></textarea><img src="//cdn.test/logo"><a href="https://id.test"><img src="data:text/plain,x"><video poster="/cover"></video><input title="src='/unrelated'" disabled><a href="/dev--demo--web/ok">done</a>`

const prefixedDocument = `<!doctype html><!-- <img src="/comment"> --><BASE HREF="/dev--demo--web/"><link rel=stylesheet href='/dev--demo--web/style.css?theme=dark#main'><form action=/dev--demo--web/login><button formaction="/dev--demo--web/save">go</button></form><script src="/dev--demo--web/_next/main.js"></script><script>fetch("/api"); const s = '<img src="/literal">'</script><style>url("/css")</style><textarea><a href="/text"></textarea><img src="//cdn.test/logo"><a href="https://id.test"><img src="data:text/plain,x"><video poster="/dev--demo--web/cover"></video><input title="src='/unrelated'" disabled><a href="/dev--demo--web/ok">done</a>`

func upstreamCookies(mount string) []string {
	return []string{
		"a=one; Path=" + mount + "/; Secure; HttpOnly; SameSite=Lax",
		"b=two; Expires=Wed, 21 Oct 2037 07:28:00 GMT; pATH=" + mount + "/api; Secure",
		"c=three; Path=/dev--demo--web/already",
		"d=four; Secure",
		"__Host-example=five; Secure; Path=/",
	}
}

func pathFixture(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("ETag", `"original"`)
	for _, item := range upstreamCookies("") {
		h.Add("Set-Cookie", item)
	}
	switch r.URL.Query().Get("case") {
	case "redirect":
		h.Set("Location", "/login")
		w.WriteHeader(303)
		return
	case "chunks":
		fmt.Fprint(w, document[:47])
		w.(http.Flusher).Flush()
		fmt.Fprint(w, document[47:])
		return
	case "large":
		fmt.Fprint(w, document)
		w.(http.Flusher).Flush()
		fmt.Fprint(w, strings.Repeat("a", 300<<10))
		return
	case "json":
		h.Set("Content-Type", "application/json")
	case "event":
		h.Set("Content-Type", "text/event-stream")
	case "download":
		h.Set("Content-Disposition", "attachment")
	case "no-transform":
		h.Set("Cache-Control", "private, no-transform")
	case "encoded":
		h.Set("Content-Encoding", "br")
	case "partial":
		w.WriteHeader(206)
	case "encoding":
		h.Set("Content-Type", "text/plain")
		fmt.Fprint(w, r.Header.Get("Accept-Encoding"))
		return
	}
	fmt.Fprint(w, document)
}

func testPathResponse(t *testing.T, client *http.Client, base, host, mount string, full bool) {
	t.Helper()
	single := &http.Client{Transport: client.Transport, Timeout: client.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	cases := []string{"html", "chunks", "redirect"}
	if full {
		cases = append(cases, "json", "event", "no-transform", "download", "encoded", "partial", "large", "encoding")
	}
	for _, kind := range cases {
		path := strings.TrimSuffix(base, "/") + mount + "/fixture?case=" + kind
		req, err := http.NewRequest("GET", path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Accept-Encoding", "gzip, br")
		resp, err := single.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got := resp.Header.Values("Set-Cookie"); !slices.Equal(got, upstreamCookies(mount)) {
			t.Fatalf("%s: incorrect cookie attributes or count, got %q", kind, got)
		}
		want := document
		switch kind {
		case "html", "chunks":
			if mount != "" {
				want = prefixedDocument
				if resp.Header.Get("ETag") != "" {
					t.Fatalf("%s retained old ETag", kind)
				}
			}
		case "redirect":
			if resp.StatusCode != 303 || resp.Header.Get("Location") != mount+"/login" {
				t.Fatal("wrong redirect")
			}
			want = ""
		case "large":
			want += strings.Repeat("a", 300<<10)
		case "encoding":
			want = "identity"
		}
		if string(data) != want {
			t.Fatalf("%s got %d bytes, wanted %d: %.620s", kind, len(data), len(want), data)
		}
	}
}
