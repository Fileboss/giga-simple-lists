package main

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testOrigin = "https://listes.test"
const testPassword = "correct-horse-battery-staple"
const newPassword = "another-long-passphrase-42"

type harness struct {
	t   *testing.T
	app *App
	db  *sql.DB
	dir string
}

type testUser struct {
	ID, Name string
}

type testSession struct {
	Token, CSRF string
	User        testUser
}

func newHarness(t *testing.T, tweak ...func(*config)) *harness {
	t.Helper()
	return newHarnessAt(t, t.TempDir(), tweak...)
}

func newHarnessAt(t *testing.T, dir string, tweak ...func(*config)) *harness {
	t.Helper()
	db, err := openDB(filepath.Join(dir, "listes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfg := config{Addr: ":0", Origin: testOrigin, TrustedProxies: []string{"127.0.0.1"}}
	for _, f := range tweak {
		f(&cfg)
	}
	app := newApp(cfg, db)
	app.loginMin = 0
	return &harness{t: t, app: app, db: db, dir: dir}
}

// useLang passe l'instance dans une langue le temps d'un test.
func useLang(t *testing.T, l string) {
	t.Helper()
	old := lang
	if err := setLang(l); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lang = old })
}

// freezeTime fige l'horloge de l'appli ; renvoie une fonction pour l'avancer.
func freezeTime(t *testing.T) func(time.Duration) {
	t.Helper()
	cur := time.Now()
	now = func() time.Time { return cur }
	t.Cleanup(func() { now = time.Now })
	return func(d time.Duration) { cur = cur.Add(d) }
}

// addUser crée un compte avec un mot de passe connu.
func (h *harness) addUser(name string) testUser {
	h.t.Helper()
	var out bytes.Buffer
	if err := adminCommand(&out, strings.NewReader(testPassword+"\n"), h.db, []string{"user", "add", name, "--password-stdin"}); err != nil {
		h.t.Fatal(err)
	}
	u, err := userByName(h.db, name)
	if err != nil {
		h.t.Fatal(err)
	}
	return testUser{ID: u.ID, Name: u.Name}
}

// session ouvre une session directement en base (la connexion elle-même est testée à part).
func (h *harness) session(u testUser) *testSession {
	h.t.Helper()
	token, s, err := createSession(h.db, u.ID, "Mozilla/5.0 (test)")
	if err != nil {
		h.t.Fatal(err)
	}
	return &testSession{Token: token, CSRF: s.CSRF, User: u}
}

func isAdmin(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var a bool
	if err := db.QueryRow(`SELECT is_admin FROM users WHERE name = ?`, name).Scan(&a); err != nil {
		t.Fatal(err)
	}
	return a
}

// ---------------------------------------------------------------------------
// Requêtes

// req construit une requête « navigateur légitime » : cookie, Origin, Sec-Fetch-Site, jeton CSRF.
func (h *harness) req(s *testSession, method, path string, body any) *http.Request {
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		r = strings.NewReader(b)
	default:
		js, _ := json.Marshal(b)
		r = bytes.NewReader(js)
	}
	req := httptest.NewRequest(method, path, r)
	req.RemoteAddr = "203.0.113.7:4444"
	if s != nil {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: s.Token})
		req.Header.Set("X-CSRF-Token", s.CSRF)
	}
	if isUnsafe(method) {
		req.Header.Set("Origin", testOrigin)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func (h *harness) serve(req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.app.routes().ServeHTTP(w, req)
	return w
}

func (h *harness) do(s *testSession, method, path string, body any) *httptest.ResponseRecorder {
	return h.serve(h.req(s, method, path, body))
}

// mustDo : la requête doit réussir ; décode la réponse JSON dans out (si non nil).
func (h *harness) mustDo(s *testSession, method, path string, body any, out any) {
	h.t.Helper()
	w := h.do(s, method, path, body)
	if w.Code >= 300 {
		h.t.Fatalf("%s %s : %d %s", method, path, w.Code, w.Body.String())
	}
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *harness) expect(code int, s *testSession, method, path string, body any) *httptest.ResponseRecorder {
	h.t.Helper()
	w := h.do(s, method, path, body)
	if w.Code != code {
		h.t.Fatalf("%s %s : attendu %d, obtenu %d %s", method, path, code, w.Code, w.Body.String())
	}
	return w
}

// formReq : formulaire envoyé par un navigateur depuis origin, avec ces cookies.
func formReq(path, origin string, v url.Values, cookies ...*http.Cookie) *http.Request {
	req := httptest.NewRequest("POST", path, strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", origin)
	req.RemoteAddr = "203.0.113.7:4444"
	for _, c := range cookies {
		req.AddCookie(c)
	}
	return req
}

// form : formulaire d'une page de l'appli (session, jeton CSRF).
func (h *harness) form(s *testSession, path string, v url.Values) *httptest.ResponseRecorder {
	v.Set("csrf", s.CSRF)
	req := formReq(path, testOrigin, v, &http.Cookie{Name: sessionCookie, Value: s.Token})
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	return h.serve(req)
}

func cookie(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name && c.Value != "" {
			return c
		}
	}
	return nil
}

func sessionFrom(w *httptest.ResponseRecorder) string {
	if c := cookie(w, sessionCookie); c != nil {
		return c.Value
	}
	return ""
}

// csrfCookie : le cookie CSRF posé par la page d'un formulaire public (/login, /invite/…).
func (h *harness) csrfCookie(path string) *http.Cookie {
	h.t.Helper()
	c := cookie(h.serve(httptest.NewRequest("GET", path, nil)), h.app.cookieName(loginCSRFCookie))
	if c == nil {
		h.t.Fatalf("%s : pas de cookie CSRF", path)
	}
	return c
}

type loginResult struct {
	Code   int
	Body   string
	Cookie *http.Cookie
}

// loginForm : connexion par le formulaire, depuis ip (derrière le reverse proxy).
func (h *harness) loginForm(ip, name, password string) loginResult {
	h.t.Helper()
	c := h.csrfCookie("/login")
	req := formReq("/login", testOrigin, url.Values{"csrf": {c.Value}, "name": {name}, "password": {password}}, c)
	req.RemoteAddr = "127.0.0.1:5555"
	req.Header.Set("X-Forwarded-For", ip)
	w := h.serve(req)
	return loginResult{Code: w.Code, Body: w.Body.String(), Cookie: cookie(w, sessionCookie)}
}

// useLink : ouvre la page d'un lien d'invitation ou de mot de passe puis envoie le formulaire.
func (h *harness) useLink(token, name, password string) *httptest.ResponseRecorder {
	h.t.Helper()
	w := h.serve(httptest.NewRequest("GET", "/invite/"+token, nil))
	if w.Code != http.StatusOK {
		return w
	}
	if w.Header().Get("Referrer-Policy") != "same-origin" {
		h.t.Fatal("page du lien sans Referrer-Policy: same-origin")
	}
	c := cookie(w, loginCSRFCookie)
	v := url.Values{"csrf": {c.Value}, "name": {name}, "password": {password}, "confirm": {password}}
	return h.serve(formReq("/invite/"+token, testOrigin, v, c))
}

// ---------------------------------------------------------------------------
// Listes

func (h *harness) createList(s *testSession, name string) *List {
	h.t.Helper()
	var l List
	h.mustDo(s, "POST", "/api/lists", map[string]string{"name": name}, &l)
	return &l
}

func (h *harness) createItem(s *testSession, listID, text string) *Item {
	h.t.Helper()
	var it Item
	h.mustDo(s, "POST", "/api/lists/"+listID+"/items", map[string]string{"text": text}, &it)
	return &it
}

func (h *harness) state(s *testSession) stateResponse {
	h.t.Helper()
	var st stateResponse
	h.mustDo(s, "GET", "/api/state", nil, &st)
	return st
}

// order : les éléments de la première liste de s, dans l'ordre, ✓ après un coché.
func (h *harness) order(s *testSession) (o string) {
	h.t.Helper()
	for _, it := range h.state(s).Lists[0].Items {
		o += it.Text
		if it.Checked {
			o += "✓"
		}
	}
	return o
}

func hasList(st stateResponse, id string) bool {
	for _, l := range st.Lists {
		if l.ID == id {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Flux SSE réel (serveur HTTP de test)

type sseEvent struct {
	Name string
	Data string
}

type sseClient struct {
	events chan sseEvent
	closed chan struct{}
}

func openSSE(t *testing.T, srvURL string, s *testSession) *sseClient {
	t.Helper()
	req, _ := http.NewRequest("GET", srvURL+"/api/events", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: s.Token})
	return openStream(t, req)
}

// openPublicSSE : flux d'un visiteur anonyme du lien public.
func openPublicSSE(t *testing.T, srvURL, token string) *sseClient {
	t.Helper()
	req, _ := http.NewRequest("GET", srvURL+"/s/"+token+"/events", nil)
	return openStream(t, req)
}

func openStream(t *testing.T, req *http.Request) *sseClient {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("SSE : %d", resp.StatusCode)
	}
	c := &sseClient{events: make(chan sseEvent, 100), closed: make(chan struct{})}
	t.Cleanup(func() { resp.Body.Close() })
	go func() {
		defer close(c.closed)
		sc := bufio.NewScanner(resp.Body)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				ev.Name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				ev.Data = strings.TrimPrefix(line, "data: ")
			case line == "" && ev.Name == "ping":
				ev = sseEvent{}
			case line == "" && ev.Name != "":
				c.events <- ev
				ev = sseEvent{}
			}
		}
	}()
	return c
}

// next attend un événement (ou échoue au bout de 2 s).
func (c *sseClient) next(t *testing.T) sseEvent {
	t.Helper()
	select {
	case ev := <-c.events:
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("aucun événement SSE reçu")
	}
	return sseEvent{}
}

// none vérifie qu'aucun événement n'arrive pendant 200 ms.
func (c *sseClient) none(t *testing.T) {
	t.Helper()
	select {
	case ev := <-c.events:
		t.Fatalf("événement inattendu : %s %s", ev.Name, ev.Data)
	case <-time.After(200 * time.Millisecond):
	}
}

// waitClosed : le serveur doit couper le flux dans les 2 s.
func (c *sseClient) waitClosed(t *testing.T, why string) {
	t.Helper()
	select {
	case <-c.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("flux toujours ouvert : " + why)
	}
}
