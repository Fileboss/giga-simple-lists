package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// Dupliquer : copie privée à soi, éléments décochés, catégories gardées ; idempotent.
func TestDuplicateList(t *testing.T) {
	useLang(t, "en")
	h := newHarness(t)
	alice := h.session(h.addUser("alice"))
	bobUser := h.addUser("bob")
	bob := h.session(bobUser)
	l := h.createList(alice, "Packing")
	h.mustDo(alice, "POST", "/api/lists/"+l.ID+"/items", map[string]any{"text": "Clothes", "category": true}, nil)
	sock := h.createItem(alice, l.ID, "Socks")
	h.expect(http.StatusOK, alice, "PATCH", "/api/items/"+sock.ID, map[string]any{"checked": true})
	h.expect(http.StatusOK, alice, "PATCH", "/api/lists/"+l.ID, map[string]any{"members": []string{bobUser.ID}})

	nonce := newID()
	var cp, again List
	h.mustDo(bob, "POST", "/api/lists/"+l.ID+"/duplicate", map[string]any{"nonce": nonce}, &cp)
	h.mustDo(bob, "POST", "/api/lists/"+l.ID+"/duplicate", map[string]any{"nonce": nonce}, &again)
	if cp.OwnerID != bobUser.ID || cp.Name != "Packing (copy)" || cp.Shared || len(cp.Members) != 0 || len(cp.Items) != 2 ||
		!cp.Items[0].Category || cp.Items[1].Checked || cp.Items[1].Text != "Socks" {
		t.Fatalf("copie : %+v", cp)
	}
	if again.ID != cp.ID || len(h.state(bob).Lists) != 2 || hasList(h.state(alice), cp.ID) {
		t.Fatal("renvoi en double, ou copie visible par le propriétaire de l'original")
	}
}

// importForm : envoi d'un fichier par le formulaire de « Mon compte ».
func (h *harness) importForm(s *testSession, content string) *httptest.ResponseRecorder {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("csrf", s.CSRF)
	fw, _ := mw.CreateFormFile("file", "lists.json")
	fw.Write([]byte(content))
	mw.Close()
	req := httptest.NewRequest("POST", "/account/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", testOrigin)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: s.Token})
	return h.serve(req)
}

// Export puis import : les listes à soi seulement, recréées à neuf (privées, jamais fusionnées).
func TestExportImport(t *testing.T) {
	useLang(t, "en")
	h := newHarness(t)
	alice, bob := h.session(h.addUser("alice")), h.session(h.addUser("bob"))
	l := h.createList(alice, "Groceries")
	h.mustDo(alice, "POST", "/api/lists/"+l.ID+"/items", map[string]any{"text": "Fruit", "category": true}, nil)
	milk := h.createItem(alice, l.ID, "Milk")
	h.expect(http.StatusOK, alice, "PATCH", "/api/items/"+milk.ID, map[string]any{"checked": true})
	h.expect(http.StatusOK, alice, "PATCH", "/api/lists/"+l.ID, map[string]any{"shared": true})
	bobs := h.createList(bob, "Bob's") // partagée ou non, la liste d'un autre n'est pas exportée
	h.expect(http.StatusOK, bob, "PATCH", "/api/lists/"+bobs.ID, map[string]any{"shared": true})

	w := h.do(alice, "GET", "/account/export", nil)
	var f exportFile
	if err := json.Unmarshal(w.Body.Bytes(), &f); err != nil || !strings.Contains(w.Header().Get("Content-Disposition"), "attachment") ||
		f.Format != exportFormat || len(f.Lists) != 1 || f.Lists[0].Name != "Groceries" || len(f.Lists[0].Items) != 2 {
		t.Fatalf("export : %d %v %s", w.Code, err, w.Body.String())
	}

	carol := h.session(h.addUser("carol"))
	if w := h.importForm(carol, w.Body.String()); w.Code != http.StatusSeeOther {
		t.Fatalf("import : %d %s", w.Code, w.Body.String())
	}
	st := h.state(carol)
	var imported *List
	for _, x := range st.Lists {
		if x.OwnerID == carol.User.ID {
			imported = x
		}
	}
	if len(st.Lists) != 3 || imported == nil || imported.Name != "Groceries" || imported.Shared || len(imported.Items) != 2 ||
		!imported.Items[0].Category || !imported.Items[1].Checked {
		t.Fatalf("après import (la sienne et les deux partagées avec tous) : %d %+v", len(st.Lists), imported)
	}
	for _, bad := range []string{`pas du json`, `{"format":"autre","version":1,"lists":[]}`, `{"format":"giga-simple-lists","version":1,"lists":[],"x":1}`,
		`{"format":"giga-simple-lists","version":1,"lists":[]} {}`} {
		if w := h.importForm(carol, bad); w.Code != http.StatusBadRequest {
			t.Fatalf("import %q : %d", bad, w.Code)
		}
	}
	if w := h.importForm(carol, strings.Repeat(" ", maxImportBytes+1)); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("import trop gros : %d", w.Code)
	}
	// Nom de compte accentué : nom de fichier encodé (RFC 2231).
	if cd := h.do(h.session(h.addUser("zoé")), "GET", "/account/export", nil).Header().Get("Content-Disposition"); !strings.Contains(cd, "filename*=utf-8''giga-simple-lists-zo%C3%A9-") {
		t.Fatalf("nom de fichier : %s", cd)
	}
}

var tokenRe = regexp.MustCompile(`value="(gsl_[A-Za-z0-9_-]+)"`)

func bearer(h *harness, token, method, path string, body any) *httptest.ResponseRecorder {
	req := h.req(nil, method, path, body)
	req.Header.Del("Origin")
	req.Header.Del("Sec-Fetch-Site")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return h.serve(req)
}

// Jeton d'API : créé dans « Mon compte », affiché une fois ; ajoute un élément à une liste
// visible, par son nom ou son identifiant ; ne sert qu'à /api/v1 ; révoqué quand le compte
// est compromis (déconnexion par l'admin, changement de mot de passe), remplacé ou retiré.
func TestAPIToken(t *testing.T) {
	useLang(t, "en")
	h := newHarness(t)
	alice, bob := h.session(h.addUser("alice")), h.session(h.addUser("bob"))
	l := h.createList(alice, "Groceries")
	private := h.createList(bob, "Secret")
	newToken := func(s *testSession) string {
		t.Helper()
		m := tokenRe.FindStringSubmatch(h.form(s, "/account/token", url.Values{}).Body.String())
		if m == nil {
			t.Fatal("pas de jeton")
		}
		return m[1]
	}
	token := newToken(alice)
	if strings.Contains(h.do(alice, "GET", "/account", nil).Body.String(), token) {
		t.Fatal("jeton réaffiché")
	}
	add := func(list, text, nonce string) (int, Item) {
		var it Item
		w := bearer(h, token, "POST", "/api/v1/items", map[string]any{"list": list, "text": text, "nonce": nonce})
		json.Unmarshal(w.Body.Bytes(), &it)
		return w.Code, it
	}
	if c, it := add("groceries", "Milk", ""); c != http.StatusCreated || it.ListID != l.ID || it.Text != "Milk" {
		t.Fatalf("ajout par nom : %d %+v", c, it)
	}
	nonce := strings.Repeat("ab", 16)
	c1, first := add(l.ID, "Eggs", nonce)
	c2, again := add(l.ID, "Eggs", nonce)
	if c1 != http.StatusCreated || c2 != http.StatusCreated || first.ID != again.ID || len(h.state(alice).Lists[0].Items) != 2 {
		t.Fatalf("par identifiant, nonce rejoué : %d %d %s %s", c1, c2, first.ID, again.ID)
	}
	for _, list := range []string{"Secret", private.ID} {
		if c, _ := add(list, "x", ""); c != http.StatusNotFound {
			t.Fatalf("liste d'un autre (%s) : %d", list, c)
		}
	}
	var lists []apiListSummary
	if w := bearer(h, token, "GET", "/api/v1/lists", nil); json.Unmarshal(w.Body.Bytes(), &lists) != nil || len(lists) != 1 || lists[0].Items != 2 {
		t.Fatalf("listes : %d %s", w.Code, w.Body.String())
	}
	// Schéma insensible à la casse (RFC 6750).
	low := h.req(nil, "GET", "/api/v1/lists", nil)
	low.Header.Set("Authorization", "bearer "+token)
	if c := h.serve(low).Code; c != http.StatusOK {
		t.Fatalf("bearer en minuscules : %d", c)
	}
	// Nom porté par plusieurs listes partagées d'autres comptes : ambigu.
	carol := h.session(h.addUser("carol"))
	for _, s := range []*testSession{bob, carol} {
		h.expect(http.StatusOK, s, "PATCH", "/api/lists/"+h.createList(s, "Hardware").ID, map[string]any{"shared": true})
	}
	if c, _ := add("hardware", "x", ""); c != http.StatusConflict {
		t.Fatalf("nom ambigu : %d", c)
	}

	// Le jeton ne sert qu'aux routes /api/v1 ; la session ne sert pas à /api/v1.
	if bearer(h, token, "GET", "/api/state", nil).Code != http.StatusUnauthorized || h.do(alice, "GET", "/api/v1/lists", nil).Code != http.StatusUnauthorized {
		t.Fatal("jeton et session interchangeables")
	}
	for _, bad := range []string{"", "gsl_faux", token + "x"} {
		if c := bearer(h, bad, "GET", "/api/v1/lists", nil).Code; c != http.StatusUnauthorized {
			t.Fatalf("jeton %q : %d", bad, c)
		}
	}

	revoked := func(tok, why string) {
		t.Helper()
		if c := bearer(h, tok, "GET", "/api/v1/lists", nil).Code; c != http.StatusUnauthorized {
			t.Fatalf("jeton après %s : %d", why, c)
		}
	}
	bt := newToken(bob)
	h.form(alice, "/admin/users/"+bob.User.ID+"/sign-out", url.Values{})
	revoked(bt, "« Déconnecter partout »")
	h.expect(http.StatusUnauthorized, bob, "GET", "/api/state", nil)
	bob = h.session(bob.User)
	bt = newToken(bob)
	h.form(bob, "/account/password", url.Values{"current": {testPassword}, "password": {newPassword}, "confirm": {newPassword}})
	revoked(bt, "changement de mot de passe")
	newToken(alice)
	revoked(token, "remplacement")
	h.form(alice, "/account/token/revoke", url.Values{})
	var n int
	if h.db.QueryRow(`SELECT count(*) FROM api_tokens WHERE user_id = ?`, alice.User.ID).Scan(&n); n != 0 {
		t.Fatal("jeton non révoqué")
	}
}

// En-tête du reverse proxy : cru seulement depuis un relais de confiance, pour un compte
// existant ; jamais pour servir un autre compte que celui de la session.
func TestAuthHeader(t *testing.T) {
	h := newHarness(t)
	h.addUser("alice")
	send := func(method, path, remote, user, cookie, csrf string) *httptest.ResponseRecorder {
		req := h.req(nil, method, path, nil)
		req.RemoteAddr = remote + ":5555"
		if user != "" {
			req.Header.Set("Remote-User", user)
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
			req.Header.Set("X-CSRF-Token", csrf)
		}
		return h.serve(req)
	}
	if c := send("GET", "/", "127.0.0.1", "alice", "", "").Code; c != http.StatusSeeOther {
		t.Fatalf("désactivé par défaut : %d", c)
	}
	h.app.cfg.AuthHeader = "Remote-User"
	w := send("GET", "/", "127.0.0.1", "Alice", "", "")
	tok := sessionFrom(w)
	if w.Code != http.StatusOK || tok == "" {
		t.Fatalf("relais de confiance : %d", w.Code)
	}
	for _, c := range [][2]string{{"203.0.113.9", "alice"}, {"127.0.0.1", "mallory"}, {"127.0.0.1", ""}} {
		if code := send("GET", "/", c[0], c[1], "", "").Code; code != http.StatusSeeOther {
			t.Fatalf("%v : %d", c, code)
		}
	}
	// /login, déjà authentifié par le proxy : directement l'appli, la session du même compte
	// est gardée (les onglets ouverts continuent d'écrire).
	if w := send("GET", "/login", "127.0.0.1", "alice", "", ""); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("/login : %d %s", w.Code, w.Header().Get("Location"))
	}
	s, _, err := lookupSession(h.db, tok)
	if err != nil {
		t.Fatal(err)
	}
	if w := send("GET", "/login", "127.0.0.1", "alice", tok, ""); w.Code != http.StatusSeeOther || sessionFrom(w) != "" {
		t.Fatalf("/login, session gardée : %d %q", w.Code, sessionFrom(w))
	}
	if c := send("POST", "/api/lists", "127.0.0.1", "alice", tok, s.CSRF).Code; c == http.StatusUnauthorized || c == http.StatusForbidden {
		t.Fatalf("écriture après /login : %d", c)
	}
	// Session révoquée : l'API répond 401 (l'appli repasse par /login et recharge la page)
	// au lieu d'ouvrir une session dont la page n'a pas le jeton CSRF (403, écritures perdues).
	deleteSession(h.db, s.Hash)
	for _, m := range []string{"GET /api/events", "GET /api/state", "POST /api/lists"} {
		method, path, _ := strings.Cut(m, " ")
		if w := send(method, path, "127.0.0.1", "alice", tok, s.CSRF); w.Code != http.StatusUnauthorized || sessionFrom(w) != "" {
			t.Fatalf("%s, session révoquée : %d %q", m, w.Code, sessionFrom(w))
		}
	}
	// Cookie d'alice, en-tête de bob : jamais servi en alice ; /login ouvre la session de bob.
	h.addUser("bob")
	tok = sessionFrom(send("GET", "/", "127.0.0.1", "alice", "", ""))
	if c := send("GET", "/api/state", "127.0.0.1", "bob", tok, "").Code; c != http.StatusUnauthorized {
		t.Fatalf("API, autre compte : %d", c)
	}
	w = send("GET", "/login", "127.0.0.1", "bob", tok, "")
	if ns, _, err := lookupSession(h.db, sessionFrom(w)); w.Code != http.StatusSeeOther || err != nil || ns.UserName != "bob" {
		t.Fatalf("/login, autre compte : %d %v", w.Code, err)
	}
	if _, _, err := lookupSession(h.db, tok); err == nil {
		t.Fatal("session d'alice gardée")
	}
}
