// Package isolation holds the cross-user isolation regression tests for the KM
// deployment. They run against a live WeKnora instance and are skipped unless
// KM_TEST_BASE_URL is set, so a plain `go test ./...` stays hermetic.
//
//	KM_TEST_BASE_URL=http://localhost:8080/api/v1 \
//	KM_TEST_STUB_HOST=172.18.17.223 \
//	go test -count=1 -v ./internal/ext/km/isolation/
//
// KM_TEST_STUB_HOST must be an address of this machine that the server may call
// (it has to be in SSRF_WHITELIST_EXTRA). It hosts a fake embedding endpoint so
// retrieval can be checked with a positive control; without it the retrieval
// checks are skipped. Test users are named kmiso_*; remove them with
// scripts/km-iso-cleanup.sh.
package isolation

import (
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	canary   = "PURPLE-ELEPHANT-4242"
	password = "Iso!Test12345"
	embedDim = 64
)

type user struct {
	token    string
	tenantID float64
}

type env struct {
	t       *testing.T
	base    string
	stubURL string
}

func (e *env) call(method, path, token string, body any, headers ...string) (int, map[string]any, string) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.base+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out, string(raw)
}

func dataField(m map[string]any, key string) string {
	d, _ := m["data"].(map[string]any)
	s, _ := d[key].(string)
	return s
}

func (e *env) newUser(name string) user {
	e.t.Helper()
	u := fmt.Sprintf("kmiso_%s_%d", name, time.Now().UnixNano())
	email := u + "@example.test"
	if st, _, raw := e.call("POST", "/auth/register", "", map[string]string{"username": u, "email": email, "password": password}); st != 201 {
		e.t.Fatalf("register %s: %d %s", u, st, raw)
	}
	st, out, raw := e.call("POST", "/auth/login", "", map[string]string{"email": email, "password": password})
	if st != 200 {
		e.t.Fatalf("login %s: %d %s", u, st, raw)
	}
	tok, _ := out["token"].(string)
	usr, _ := out["user"].(map[string]any)
	tid, _ := usr["tenant_id"].(float64)
	if tok == "" || tid == 0 {
		e.t.Fatalf("login %s: missing token or tenant: %s", u, raw)
	}
	return user{token: tok, tenantID: tid}
}

func (e *env) newModel(u user) string {
	e.t.Helper()
	st, out, raw := e.call("POST", "/models", u.token, map[string]any{
		"name": "stub-embed", "type": "Embedding", "source": "remote",
		"parameters": map[string]any{
			"base_url": e.stubURL + "/v1", "api_key": "x", "interface_type": "openai",
			"embedding_parameters": map[string]any{"dimension": embedDim},
		},
	})
	if st != 201 {
		e.t.Fatalf("create model: %d %s", st, raw)
	}
	return dataField(out, "id")
}

func (e *env) newKB(u user, name, modelID string) string {
	e.t.Helper()
	body := map[string]any{"name": name}
	if modelID != "" {
		body["embedding_model_id"] = modelID
	}
	st, out, raw := e.call("POST", "/knowledge-bases", u.token, body)
	if st != 201 {
		e.t.Fatalf("create kb: %d %s", st, raw)
	}
	id := dataField(out, "id")
	e.t.Cleanup(func() { e.call("DELETE", "/knowledge-bases/"+id, u.token, nil) })
	return id
}

// stubEmbedding serves a deterministic bag-of-words embedding so a query that
// shares words with a document is its nearest neighbour.
func stubEmbedding(t *testing.T, host string) *httptest.Server {
	l, err := net.Listen("tcp", host+":0")
	if err != nil {
		t.Fatalf("listen on %s: %v", host, err)
	}
	words := regexp.MustCompile(`[A-Za-z0-9\-]+`)
	vec := func(s string) []float64 {
		v := make([]float64, embedDim)
		for _, w := range words.FindAllString(strings.ToLower(s), -1) {
			h := md5.Sum([]byte(w))
			v[binary.BigEndian.Uint64(h[8:])%embedDim]++
		}
		var n float64
		for _, x := range v {
			n += x * x
		}
		if n = math.Sqrt(n); n == 0 {
			n = 1
		}
		for i := range v {
			v[i] /= n
		}
		return v
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input any `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var in []string
		switch x := req.Input.(type) {
		case string:
			in = []string{x}
		case []any:
			for _, i := range x {
				s, _ := i.(string)
				in = append(in, s)
			}
		}
		data := make([]map[string]any, len(in))
		for i, s := range in {
			data[i] = map[string]any{"object": "embedding", "index": i, "embedding": vec(s)}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "model": "stub", "data": data,
			"usage": map[string]int{"prompt_tokens": 1, "total_tokens": 1}})
	}))
	srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func newEnv(t *testing.T) *env {
	base := os.Getenv("KM_TEST_BASE_URL")
	if base == "" {
		t.Skip("KM_TEST_BASE_URL not set")
	}
	e := &env{t: t, base: strings.TrimRight(base, "/")}
	if host := os.Getenv("KM_TEST_STUB_HOST"); host != "" {
		e.stubURL = stubEmbedding(t, host).URL
	}
	return e
}

func (e *env) needStub() {
	if e.stubURL == "" {
		e.t.Skip("KM_TEST_STUB_HOST not set: retrieval checks need a reachable embedding stub")
	}
}

func (e *env) expect(label string, got int, want ...int) {
	e.t.Helper()
	for _, w := range want {
		if got == w {
			return
		}
	}
	e.t.Errorf("%s: status %d, want one of %v", label, got, want)
}

func (e *env) search(u user, kb string) (int, int) {
	st, out, _ := e.call("POST", "/knowledge-search", u.token, map[string]any{"query": canary, "knowledge_base_ids": []string{kb}})
	hits, _ := out["data"].([]any)
	return st, len(hits)
}

// waitIndexed blocks until the owner can find the canary, which proves that a
// later empty result for someone else is filtering, not a broken index.
func (e *env) waitIndexed(owner user, kb string) {
	e.t.Helper()
	for i := 0; i < 24; i++ {
		if st, n := e.search(owner, kb); st == 200 && n > 0 {
			return
		}
		time.Sleep(5 * time.Second)
	}
	e.t.Fatal("owner could not retrieve the canary document: indexing failed, isolation results would be meaningless")
}

func (e *env) addCanary(owner user, kb string) string {
	e.t.Helper()
	st, out, raw := e.call("POST", "/knowledge-bases/"+kb+"/knowledge/manual", owner.token,
		map[string]any{"title": "secret doc", "content": "The isolation canary phrase is " + canary + ".", "status": "publish"})
	if st != 200 {
		e.t.Fatalf("add knowledge: %d %s", st, raw)
	}
	return dataField(out, "id")
}

func TestPersonalTenantsAreDistinct(t *testing.T) {
	e := newEnv(t)
	a, b := e.newUser("a"), e.newUser("b")
	if a.tenantID == b.tenantID {
		t.Fatalf("users share tenant %v; each user must get a personal tenant", a.tenantID)
	}
}

func TestCrossTenantAccessIsDenied(t *testing.T) {
	e := newEnv(t)
	a, b := e.newUser("a"), e.newUser("b")
	kb := e.newKB(a, "iso-private", "")

	for _, c := range []struct{ m, p string }{
		{"GET", "/knowledge-bases/" + kb},
		{"GET", "/knowledge-bases/" + kb + "/knowledge?page=1&page_size=5"},
		{"GET", "/knowledge-bases/" + kb + "/hybrid-search?query_text=x"},
	} {
		st, _, _ := e.call(c.m, c.p, b.token, nil)
		e.expect("B "+c.m+" "+c.p, st, 403)
	}
	st, _, _ := e.call("PUT", "/knowledge-bases/"+kb, b.token, map[string]any{"name": "hijack"})
	e.expect("B update kb", st, 403)
	st, _, _ = e.call("DELETE", "/knowledge-bases/"+kb, b.token, nil)
	e.expect("B delete kb", st, 403)
	st, _, _ = e.call("POST", "/knowledge-bases/"+kb+"/knowledge/manual", b.token, map[string]any{"title": "x", "content": "y", "status": "publish"})
	e.expect("B write knowledge", st, 403)

	st, out, _ := e.call("GET", "/knowledge-bases", b.token, nil)
	e.expect("B list kbs", st, 200)
	if list, _ := out["data"].([]any); strings.Contains(fmt.Sprint(list), kb) {
		t.Errorf("B's knowledge base list contains A's kb %s", kb)
	}

	st, _, _ = e.call("GET", "/knowledge-bases/"+kb, b.token, nil, "X-Tenant-ID", fmt.Sprint(int64(a.tenantID)))
	e.expect("B with spoofed X-Tenant-ID", st, 403)
	st, _, _ = e.call("GET", "/knowledge-bases/"+kb, a.token, nil)
	e.expect("A reads own kb", st, 200)
}

func TestSessionsAreIsolated(t *testing.T) {
	e := newEnv(t)
	a, b := e.newUser("a"), e.newUser("b")
	st, out, raw := e.call("POST", "/sessions", a.token, map[string]any{"title": "iso session"})
	if st != 201 {
		t.Fatalf("create session: %d %s", st, raw)
	}
	sid := dataField(out, "id")
	t.Cleanup(func() { e.call("DELETE", "/sessions/"+sid, a.token, nil) })
	for _, p := range []struct{ m, p string }{{"GET", "/sessions/" + sid}, {"GET", "/messages/" + sid + "/load"}, {"DELETE", "/sessions/" + sid}} {
		st, _, _ := e.call(p.m, p.p, b.token, nil)
		e.expect("B "+p.m+" "+p.p, st, 403, 404)
	}
	st, _, _ = e.call("GET", "/sessions/"+sid, a.token, nil)
	e.expect("A reads own session", st, 200)
}

func TestRetrievalDoesNotLeakAcrossTenants(t *testing.T) {
	e := newEnv(t)
	e.needStub()
	a, b := e.newUser("a"), e.newUser("b")
	kb := e.newKB(a, "iso-retrieval", e.newModel(a))
	kid := e.addCanary(a, kb)
	e.waitIndexed(a, kb)

	for _, body := range []map[string]any{
		{"query": canary, "knowledge_base_ids": []string{kb}},
		{"query": canary, "knowledge_base_id": kb},
		{"query": canary, "knowledge_ids": []string{kid}},
	} {
		st, out, raw := e.call("POST", "/knowledge-search", b.token, body)
		if st == 200 {
			if hits, _ := out["data"].([]any); len(hits) != 0 || strings.Contains(raw, canary) {
				t.Errorf("B retrieved A's document with %v: %s", body, raw)
			}
		} else {
			e.expect("B knowledge-search", st, 400, 403)
		}
	}
}

func TestOrganizationShareGrantsReadOnlyAndRevokes(t *testing.T) {
	e := newEnv(t)
	e.needStub()
	a, b, c := e.newUser("a"), e.newUser("b"), e.newUser("c")
	kb := e.newKB(a, "iso-shared", e.newModel(a))
	kid := e.addCanary(a, kb)
	e.waitIndexed(a, kb)

	st, out, raw := e.call("POST", "/organizations", a.token, map[string]any{"name": fmt.Sprintf("iso-org-%d", time.Now().UnixNano()), "description": "iso"})
	if st != 201 {
		t.Fatalf("create org: %d %s", st, raw)
	}
	oid := dataField(out, "id")
	t.Cleanup(func() { e.call("DELETE", "/organizations/"+oid, a.token, nil) })
	st, _, _ = e.call("POST", "/organizations/join", b.token, map[string]any{"invite_code": dataField(out, "invite_code")})
	e.expect("B joins org", st, 200)

	denied := func(label string, u user) {
		st, _, _ := e.call("GET", "/knowledge-bases/"+kb, u.token, nil)
		e.expect(label+" read kb", st, 403)
		st, _, _ = e.call("GET", "/knowledge/"+kid, u.token, nil)
		e.expect(label+" read knowledge", st, 403)
		if st, n := e.search(u, kb); st == 200 && n != 0 {
			t.Errorf("%s retrieved %d hits from a kb that is not shared with them", label, n)
		}
	}
	denied("member before share: B", b)
	denied("outsider: C", c)

	st, out, raw = e.call("POST", "/knowledge-bases/"+kb+"/shares", a.token, map[string]any{"organization_id": oid, "permission": "viewer"})
	if st != 201 {
		t.Fatalf("share kb: %d %s", st, raw)
	}
	shareID := dataField(out, "id")

	st, _, _ = e.call("GET", "/knowledge-bases/"+kb, b.token, nil)
	e.expect("B read shared kb", st, 200)
	st, _, _ = e.call("GET", "/knowledge/"+kid, b.token, nil)
	e.expect("B read shared knowledge", st, 200)
	if st, n := e.search(b, kb); st != 200 || n == 0 {
		t.Errorf("B should retrieve the shared document: status %d hits %d", st, n)
	}
	st, _, _ = e.call("PUT", "/knowledge-bases/"+kb, b.token, map[string]any{"name": "hijack"})
	e.expect("B (viewer) update kb", st, 403)
	st, _, _ = e.call("POST", "/knowledge-bases/"+kb+"/knowledge/manual", b.token, map[string]any{"title": "x", "content": "y", "status": "publish"})
	e.expect("B (viewer) write knowledge", st, 403)
	st, _, _ = e.call("DELETE", "/knowledge/"+kid, b.token, nil)
	e.expect("B (viewer) delete knowledge", st, 403)
	denied("outsider after share: C", c)

	st, _, _ = e.call("DELETE", "/knowledge-bases/"+kb+"/shares/"+shareID, a.token, nil)
	e.expect("A revokes share", st, 200)
	denied("member after revoke: B", b)
}
