package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var linkRe = regexp.MustCompile(`/invite/([A-Za-z0-9_-]{43})`)

// newLink : l'admin crée un lien depuis la page ; renvoie le jeton affiché.
func (h *harness) newLink(admin *testSession, path string, v url.Values) string {
	h.t.Helper()
	w := h.form(admin, path, v)
	m := linkRe.FindStringSubmatch(w.Body.String())
	if w.Code != http.StatusOK || m == nil {
		h.t.Fatalf("%s : %d %s", path, w.Code, w.Body.String())
	}
	return m[1]
}

// Premier démarrage : un lien de premier compte (admin), renouvelé à chaque démarrage tant
// qu'aucun compte n'existe.
func TestSetupInvitation(t *testing.T) {
	h := newHarness(t)
	first, err := setupInvitation(h.db)
	if err != nil || first == "" {
		t.Fatalf("%q %v", first, err)
	}
	second, _ := setupInvitation(h.db)
	if w := h.useLink(first, "alice", testPassword); w.Code != http.StatusNotFound {
		t.Fatalf("ancien lien : %d", w.Code)
	}
	if w := h.useLink(second, "alice", testPassword); w.Code != http.StatusSeeOther || sessionFrom(w) == "" || !isAdmin(t, h.db, "alice") {
		t.Fatalf("premier compte : %d %s", w.Code, w.Body.String())
	}
	if tok, _ := setupInvitation(h.db); tok != "" {
		t.Fatal("lien de premier compte alors qu'un compte existe")
	}
}

// Invitation : nom pris ou mot de passe court refusés sans consommer le lien, formulaire
// refusé (CSRF, autre adresse que LISTES_ORIGIN) expliqué par une page, usage unique, expiration.
func TestInvitationFlow(t *testing.T) {
	useLang(t, "en")
	h := newHarness(t)
	admin := h.session(h.addUser("alice"))
	token := h.newLink(admin, "/admin/invites", url.Values{})

	v := url.Values{"csrf": {"x"}, "name": {"bob"}, "password": {testPassword}, "confirm": {testPassword}}
	if w := h.serve(formReq("/invite/"+token, testOrigin, v, &http.Cookie{Name: loginCSRFCookie, Value: "y"})); w.Code != http.StatusForbidden {
		t.Fatalf("jeton faux : %d", w.Code)
	}
	if w := h.serve(formReq("/invite/"+token, testOrigin, v)); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "<form") {
		t.Fatalf("cookie périmé : %d %s", w.Code, w.Body.String())
	}
	w := h.serve(formReq("/invite/"+token, "http://192.168.1.10:5240", v))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "LISTES_ORIGIN") || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("autre origine : %d %q %s", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	if w := h.useLink(token, "ALICE", testPassword); w.Code != http.StatusBadRequest {
		t.Fatalf("nom pris : %d", w.Code)
	}
	if w := h.useLink(token, "bob", "court"); w.Code != http.StatusBadRequest {
		t.Fatalf("mot de passe court : %d", w.Code)
	}
	if w := h.useLink(token, "bob", testPassword); w.Code != http.StatusSeeOther || sessionFrom(w) == "" || isAdmin(t, h.db, "bob") {
		t.Fatalf("invitation : %d %s", w.Code, w.Body.String())
	}
	if res := h.loginForm("198.51.100.9", "bob", testPassword); res.Code != http.StatusSeeOther {
		t.Fatal("connexion du nouveau compte")
	}
	if w := h.useLink(token, "carol", testPassword); w.Code != http.StatusNotFound {
		t.Fatalf("second usage : %d", w.Code)
	}

	token = h.newLink(admin, "/admin/invites", url.Values{"admin": {"on"}})
	if h.useLink(token, "carol", testPassword); !isAdmin(t, h.db, "carol") {
		t.Fatal("invitation admin")
	}
	token = h.newLink(admin, "/admin/invites", url.Values{})
	freezeTime(t)(inviteTTL + time.Minute)
	if w := h.useLink(token, "dave", testPassword); w.Code != http.StatusNotFound {
		t.Fatalf("lien expiré : %d", w.Code)
	}
}

// Administration : réservée aux admins (404 sinon), protégée contre le CSRF.
func TestAdminAccess(t *testing.T) {
	h := newHarness(t)
	admin := h.session(h.addUser("alice"))
	bob := h.session(h.addUser("bob"))
	if w := h.do(bob, "GET", "/admin", nil); w.Code != http.StatusNotFound {
		t.Fatalf("non admin : %d", w.Code)
	}
	if w := h.form(bob, "/admin/invites", url.Values{}); w.Code != http.StatusNotFound {
		t.Fatalf("non admin, POST : %d", w.Code)
	}
	if w := h.do(admin, "GET", "/admin", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "bob") {
		t.Fatalf("admin : %d", w.Code)
	}
	if w := h.serve(formReq("/admin/invites", testOrigin, url.Values{}, &http.Cookie{Name: sessionCookie, Value: admin.Token})); w.Code != http.StatusForbidden {
		t.Fatalf("sans CSRF : %d", w.Code)
	}
	if !strings.Contains(h.do(admin, "GET", "/", nil).Body.String(), `href="/admin"`) ||
		strings.Contains(h.do(bob, "GET", "/", nil).Body.String(), `href="/admin"`) {
		t.Fatal("lien d'administration dans le pied de page")
	}
}

// Changer de mot de passe (soi-même, ou par un lien de l'admin) révoque toutes les
// anciennes sessions ; l'appareil qui l'a changé reçoit une nouvelle session.
func TestPasswordChange(t *testing.T) {
	h := newHarness(t)
	admin := h.session(h.addUser("alice"))
	bobUser := h.addUser("bob")
	s, other := h.session(bobUser), h.session(bobUser)
	change := func(current, next, confirm string) *httptest.ResponseRecorder {
		return h.form(s, "/account/password", url.Values{"current": {current}, "password": {next}, "confirm": {confirm}})
	}
	if c := change(testPassword, newPassword, newPassword+"x").Code; c != http.StatusBadRequest {
		t.Fatalf("confirmation différente : %d", c)
	}
	if c := change("mauvais", newPassword, newPassword).Code; c != http.StatusUnauthorized {
		t.Fatalf("mot de passe actuel faux : %d", c)
	}
	w := change(testPassword, newPassword, newPassword)
	tok := sessionFrom(w)
	if w.Code != http.StatusSeeOther || tok == "" || tok == s.Token {
		t.Fatalf("changement : %d", w.Code)
	}
	h.expect(http.StatusUnauthorized, s, "GET", "/api/state", nil)
	h.expect(http.StatusUnauthorized, other, "GET", "/api/state", nil)
	h.expect(http.StatusOK, &testSession{Token: tok}, "GET", "/api/state", nil)

	// Lien de l'admin : le nom n'est pas demandé, l'ancien mot de passe ne sert plus.
	if w := h.useLink(h.newLink(admin, "/admin/users/"+bobUser.ID+"/reset", url.Values{}), "", testPassword); w.Code != http.StatusSeeOther || sessionFrom(w) == "" {
		t.Fatalf("lien : %d %s", w.Code, w.Body.String())
	}
	h.expect(http.StatusUnauthorized, &testSession{Token: tok}, "GET", "/api/state", nil)
	if res := h.loginForm("198.51.100.10", "bob", newPassword); res.Code == http.StatusSeeOther {
		t.Fatal("ancien mot de passe accepté")
	}
	if res := h.loginForm("198.51.100.11", "bob", testPassword); res.Code != http.StatusSeeOther {
		t.Fatal("nouveau mot de passe refusé")
	}
}

func TestAccountSessions(t *testing.T) {
	h := newHarness(t)
	u := h.addUser("alice")
	s, other, third := h.session(u), h.session(u), h.session(u)
	bob := h.session(h.addUser("bob"))
	ids := regexp.MustCompile(`/account/sessions/([0-9a-f]{64})/revoke`).FindAllStringSubmatch(h.do(s, "GET", "/account", nil).Body.String(), -1)
	if len(ids) != 2 {
		t.Fatalf("%d sessions révocables (attendu : 2, sans la courante)", len(ids))
	}
	if w := h.form(bob, "/account/sessions/"+ids[0][1]+"/revoke", url.Values{}); w.Code != http.StatusNotFound {
		t.Fatalf("session d'un autre : %d", w.Code)
	}
	if w := h.form(s, "/account/sessions/"+ids[0][1]+"/revoke", url.Values{}); w.Code != http.StatusSeeOther {
		t.Fatalf("révocation : %d", w.Code)
	}
	if h.do(other, "GET", "/api/state", nil).Code+h.do(third, "GET", "/api/state", nil).Code != http.StatusOK+http.StatusUnauthorized {
		t.Fatal("une seule session doit être révoquée")
	}
	h.form(s, "/account/sessions/revoke-others", url.Values{})
	h.expect(http.StatusUnauthorized, other, "GET", "/api/state", nil)
	h.expect(http.StatusUnauthorized, third, "GET", "/api/state", nil)
	h.expect(http.StatusOK, s, "GET", "/api/state", nil)
	h.expect(http.StatusOK, bob, "GET", "/api/state", nil)
}

// Rôles : l'instance garde toujours un admin ; un admin rétrogradé ou supprimé perd ses
// liens en attente.
func TestAdminRoles(t *testing.T) {
	h := newHarness(t)
	aliceUser := h.addUser("alice")
	admin := h.session(aliceUser)
	bobUser := h.addUser("bob")
	role := func(id, v string) int {
		return h.form(admin, "/admin/users/"+id+"/role", url.Values{"admin": {v}}).Code
	}
	if c := role(aliceUser.ID, "0"); c != http.StatusBadRequest {
		t.Fatalf("retrait du dernier admin : %d", c)
	}
	if w := h.form(admin, "/admin/users/"+aliceUser.ID+"/delete", url.Values{}); w.Code != http.StatusBadRequest {
		t.Fatalf("suppression de son propre compte : %d", w.Code)
	}
	role(bobUser.ID, "1")
	bob := h.session(bobUser)
	invite := h.newLink(bob, "/admin/invites", url.Values{"admin": {"on"}})
	role(bobUser.ID, "0")
	if w := h.useLink(invite, "mallory", testPassword); w.Code != http.StatusNotFound {
		t.Fatalf("lien d'un admin rétrogradé : %d", w.Code)
	}
	role(bobUser.ID, "1")
	invite = h.newLink(bob, "/admin/invites", url.Values{"admin": {"on"}})
	if c := role(aliceUser.ID, "0"); c != http.StatusSeeOther {
		t.Fatalf("retrait avec un autre admin : %d", c)
	}
	h.expect(http.StatusNotFound, admin, "GET", "/admin", nil)
	h.form(bob, "/admin/users/"+bobUser.ID+"/role", url.Values{"admin": {"0"}}) // dernier admin : refusé
	if !isAdmin(t, h.db, "bob") {
		t.Fatal("instance sans admin")
	}
	h.form(bob, "/admin/users/"+aliceUser.ID+"/role", url.Values{"admin": {"1"}})
	if w := h.form(admin, "/admin/users/"+bobUser.ID+"/delete", url.Values{}); w.Code != http.StatusSeeOther {
		t.Fatalf("suppression : %d", w.Code)
	}
	if w := h.useLink(invite, "mallory", testPassword); w.Code != http.StatusNotFound {
		t.Fatalf("lien d'un compte supprimé : %d", w.Code)
	}
}

// Deux retraits simultanés ne laissent jamais l'instance sans admin.
func TestLastAdminConcurrent(t *testing.T) {
	h := newHarness(t)
	alice, bob := h.addUser("alice"), h.addUser("bob")
	for i := 0; i < 50; i++ {
		h.db.Exec(`UPDATE users SET is_admin = 1`)
		var wg sync.WaitGroup
		for _, id := range []string{alice.ID, bob.ID} {
			wg.Go(func() { inTx(h.db, func(tx *sql.Tx) error { return setAdmin(tx, id, false) }) })
		}
		wg.Wait()
		var n int
		h.db.QueryRow(`SELECT count(*) FROM users WHERE is_admin = 1`).Scan(&n)
		if n != 1 {
			t.Fatalf("essai %d : %d admin(s)", i, n)
		}
	}
}

// Suppression d'un compte : ses sessions tombent, ses listes partagées disparaissent chez les
// autres, et les autres membres de ses listes partagées reçoivent les membres à jour.
func TestAdminDeleteUser(t *testing.T) {
	h := newHarness(t)
	admin := h.session(h.addUser("alice"))
	bobUser, carolUser := h.addUser("bob"), h.addUser("carol")
	bob := h.session(bobUser)
	var shared List
	h.mustDo(bob, "POST", "/api/lists", map[string]any{"name": "Courses", "color": colors[0].Key, "shared": true}, &shared)
	l := h.createList(admin, "Travaux")
	h.expect(http.StatusOK, admin, "PATCH", "/api/lists/"+l.ID, map[string]any{"members": []string{bobUser.ID, carolUser.ID}})
	srv := httptest.NewServer(h.app.routes())
	t.Cleanup(srv.Close)
	evC := openSSE(t, srv.URL, h.session(carolUser))

	if w := h.form(admin, "/admin/users/"+bobUser.ID+"/delete", url.Values{}); w.Code != http.StatusSeeOther {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if hasList(h.state(admin), shared.ID) {
		t.Fatal("liste d'un compte supprimé encore visible")
	}
	h.expect(http.StatusUnauthorized, bob, "GET", "/api/state", nil)
	if _, err := userByName(h.db, "bob"); err == nil {
		t.Fatal("compte encore là")
	}
	for {
		ev := evC.next(t)
		var got List
		if ev.Name == evList && json.Unmarshal([]byte(ev.Data), &got) == nil && got.ID == l.ID {
			if len(got.Members) != 1 || got.Members[0].ID != carolUser.ID {
				t.Fatalf("carol : %s", ev.Data)
			}
			break
		}
	}
}

func TestDeviceName(t *testing.T) {
	useLang(t, "en")
	for ua, want := range map[string]string{
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1": "Safari on iPhone",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:140.0) Gecko/20100101 Firefox/140.0":                                                    "Firefox on macOS",
		"Mozilla/5.0 (Linux; Android 15) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Mobile Safari/537.36":                                "Chrome on Android",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36 Edg/140.0":                   "Edge on Windows",
		"curl/8.0": "Unknown device",
	} {
		if got := deviceName(ua); got != want {
			t.Errorf("%q : %q, attendu %q", ua, got, want)
		}
	}
}
