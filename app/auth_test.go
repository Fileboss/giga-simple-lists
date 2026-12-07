package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPasswordHash(t *testing.T) {
	h := hashPassword("un mot de passe")
	if !strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$") || !verifyPassword(h, "un mot de passe") || hashPassword("x") == hashPassword("x") {
		t.Fatalf("empreinte (paramètres, vérification ou sel) : %s", h)
	}
	for _, bad := range []string{"", "un mot de pass", "un mot de passe "} {
		if verifyPassword(h, bad) {
			t.Fatalf("mot de passe %q accepté", bad)
		}
	}
	if verifyPassword("$argon2i$v=19$m=19456,t=2,p=1$AAAA$AAAA", "x") || verifyPassword("n'importe quoi", "x") {
		t.Fatal("empreinte invalide acceptée")
	}
}

func TestLoginSuccessAndCookie(t *testing.T) {
	h := newHarness(t)
	h.addUser("alice")
	res := h.loginForm("198.51.100.1", "alice", testPassword)
	c := res.Cookie
	if res.Code != http.StatusSeeOther || c == nil {
		t.Fatalf("connexion refusée : %d %s", res.Code, res.Body)
	}
	// Lax : une appli installée sur l'écran d'accueil s'ouvre comme une navigation venue d'ailleurs.
	if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" ||
		c.MaxAge < int((89*24*time.Hour).Seconds()) || len(c.Value) < 43 { // 256 bits en base64url
		t.Fatalf("cookie : %+v", c)
	}
	// Seul le hash du jeton est en base.
	var n, clear int
	h.db.QueryRow(`SELECT count(*) FROM sessions WHERE token_hash = ?`, tokenHash(c.Value)).Scan(&n)
	h.db.QueryRow(`SELECT count(*) FROM sessions WHERE token_hash = ? OR csrf_token = ?`, []byte(c.Value), c.Value).Scan(&clear)
	if n != 1 || clear != 0 {
		t.Fatal("session absente ou jeton stocké en clair")
	}
	if w := h.do(&testSession{Token: c.Value}, "GET", "/", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `name="csrf-token"`) {
		t.Fatalf("page : %d", w.Code)
	}
	if r := h.loginForm("198.51.100.1", "alice", testPassword); r.Cookie == nil || r.Cookie.Value == c.Value {
		t.Fatal("même session pour deux connexions")
	}
}

// Tous les échecs se ressemblent : même page, même message, même durée (loginMin), qu'il
// s'agisse d'un compte inconnu, d'un mauvais mot de passe ou d'une IP bloquée.
func TestLoginFailuresLookIdentical(t *testing.T) {
	h := newHarness(t)
	h.app.loginMin = 400 * time.Millisecond
	h.addUser("alice")
	for i := int64(0); i < ipRule.threshold; i++ {
		recordFailure(h.db, ipKey("198.51.100.9"), ipRule)
	}
	var ref string
	for _, c := range []struct{ ip, name, pw string }{
		{"198.51.100.1", "mallory", testPassword},
		{"198.51.100.2", "alice", "mauvais"},
		{"198.51.100.3", "alice", ""},
		{"198.51.100.4", "alice", strings.Repeat("x", 2000)},
		{"198.51.100.9", "alice", testPassword},
	} {
		start := time.Now()
		r := h.loginForm(c.ip, c.name, c.pw)
		d := time.Since(start)
		body := stripCSRF(r.Body) // le corps ne diffère que par le jeton CSRF
		if r.Code != http.StatusUnauthorized || r.Cookie != nil || !strings.Contains(body, T("login.failed")) {
			t.Fatalf("%v : %d", c, r.Code)
		}
		if d < 400*time.Millisecond || d > 650*time.Millisecond {
			t.Fatalf("%v : %v (attendu ≈ 400 ms)", c, d)
		}
		if ref == "" {
			ref = body
		} else if body != ref {
			t.Fatalf("%v : réponse différente", c)
		}
	}
}

func stripCSRF(body string) string {
	i := strings.Index(body, `name="csrf" value="`)
	if i < 0 {
		return body
	}
	j := strings.Index(body[i+19:], `"`)
	return body[:i] + body[i+19+j:]
}

// Par IP : blocage après le seuil, même avec les bons identifiants, gardé en base (il survit
// à un redémarrage), et pour tout le /64 en IPv6.
func TestLoginRateLimitPerIP(t *testing.T) {
	h := newHarness(t)
	freezeTime(t)
	h.addUser("alice")
	for i := int64(0); i < ipRule.threshold; i++ {
		h.loginForm(fmt.Sprintf("2001:db8:1:2::%x", i+1), fmt.Sprintf("inconnu%d", i), "x") // comptes différents : seule la limite par IP joue
	}
	if r := newHarnessAt(t, h.dir).loginForm("2001:db8:1:2::ffff", "alice", testPassword); r.Cookie != nil {
		t.Fatal("même /64, après redémarrage : la tentative doit être bloquée")
	}
	if r := h.loginForm("2001:db8:1:3::1", "alice", testPassword); r.Cookie == nil {
		t.Fatal("autre /64 bloqué à tort")
	}
}

// Par compte : pas de blocage (un tiers ne doit pas pouvoir verrouiller un compte), un
// ralentissement plafonné à 1 min, qui allonge le délai d'écriture : la réponse arrive même
// au-delà de WriteTimeout. Le succès remet le compteur à zéro.
func TestLoginPerAccountSlowdown(t *testing.T) {
	for f, d := range map[int64]time.Duration{4: 0, 5: time.Second, 6: 2 * time.Second, 8: 8 * time.Second, 11: time.Minute, 40: time.Minute} {
		if got := accountRule.delay(f); got != d {
			t.Errorf("%d échecs : %v, attendu %v", f, got, d)
		}
	}
	if accountRule.block || !ipRule.block {
		t.Fatal("seule la limite par IP bloque")
	}

	h := newHarness(t)
	saved := accountRule
	accountRule.base, accountRule.max = 200*time.Millisecond, time.Second
	t.Cleanup(func() { accountRule = saved })
	h.addUser("alice")
	for i := 0; i < 6; i++ { // 6 IP : aucune n'atteint la limite par IP ; délai suivant : 2 × base
		h.loginForm(fmt.Sprintf("198.51.100.%d", 30+i), "alice", "mauvais")
	}
	srv := httptest.NewUnstartedServer(h.app.routes())
	srv.Config.WriteTimeout = 300 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	c := resp.Cookies()[0]
	req, _ := http.NewRequest("POST", srv.URL+"/login", strings.NewReader(url.Values{"csrf": {c.Value}, "name": {"alice"}, "password": {testPassword}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", testOrigin)
	req.AddCookie(c)
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	start := time.Now()
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("réponse perdue : %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || time.Since(start) < 400*time.Millisecond {
		t.Fatalf("statut %d après %v : attendu une connexion ralentie", resp.StatusCode, time.Since(start))
	}
	if d, _ := accountDelay(h.db, userKey("alice")); d != 0 {
		t.Fatalf("délai après succès : %v", d)
	}
}

func TestSessionSlidingAndAbsoluteExpiry(t *testing.T) {
	h := newHarness(t)
	advance := freezeTime(t)
	a := h.addUser("alice")
	idle := h.session(a)
	advance(91 * 24 * time.Hour) // sans activité pendant plus de 90 jours : expirée
	h.expect(http.StatusUnauthorized, idle, "GET", "/api/state", nil)

	// Utilisée régulièrement : prolongée, mais jamais au-delà de 180 jours.
	s := h.session(a)
	for i := 0; i < 2; i++ {
		advance(89 * 24 * time.Hour)
		if w := h.expect(http.StatusOK, s, "GET", "/api/state", nil); sessionFrom(w) == "" {
			t.Fatal("cookie non renouvelé")
		}
	}
	advance(3 * 24 * time.Hour)
	h.expect(http.StatusUnauthorized, s, "GET", "/api/state", nil)
}

func TestLogoutIsServerSide(t *testing.T) {
	h := newHarness(t)
	s := h.session(h.addUser("alice"))
	if w := h.form(s, "/logout", url.Values{}); w.Code != http.StatusSeeOther {
		t.Fatalf("déconnexion : %d %s", w.Code, w.Body.String())
	}
	h.expect(http.StatusUnauthorized, s, "GET", "/api/state", nil) // le jeton volé avant ne sert plus
}

// Ligne de commande : création de comptes, invitation, réinitialisation, rôle admin,
// révocation des sessions.
func TestCLI(t *testing.T) {
	useLang(t, "en")
	h := newHarness(t)
	setup, _ := setupInvitation(h.db)
	run := func(stdin string, args ...string) (string, error) {
		var out bytes.Buffer
		err := adminCommand(&out, strings.NewReader(stdin), h.db, args)
		return out.String(), err
	}
	// Premier compte : mot de passe généré, admin ; le lien écrit dans les journaux ne sert plus.
	if o, err := run("", "user", "add", "zoé"); err != nil || !strings.Contains(o, "Password") || !isAdmin(t, h.db, "zoé") {
		t.Fatalf("user add : %v %s", err, o)
	}
	if w := h.useLink(setup, "eve", testPassword); w.Code != http.StatusNotFound {
		t.Fatalf("lien de premier compte encore valable : %d", w.Code)
	}
	a, b := h.addUser("alice"), h.addUser("bob")
	for _, args := range [][]string{
		{"user", "add", "ZOÉ"}, {"user", "add", ""}, {"user", "add", "a b"}, {"user", "add", "<script>"}, {"user", "add", strings.Repeat("a", 33)},
		{"user", "admin", "zoé", "--revoke"}, // dernier admin
		{"user", "admin", "bob", "--revok"}, {"user", "admin", "bob", "-r"}, {"user", "admin", "bob", "--revoke", "x"},
	} {
		if _, err := run("", args...); err == nil {
			t.Fatalf("%v accepté", args)
		}
	}
	if _, err := run("court\n", "user", "add", "carol", "--password-stdin"); err == nil {
		t.Fatal("mot de passe court accepté")
	}
	if isAdmin(t, h.db, "bob") {
		t.Fatal("faute de frappe : bob promu")
	}
	if _, err := run("", "user", "admin", "bob"); err != nil || !isAdmin(t, h.db, "bob") {
		t.Fatalf("promotion : %v", err)
	}

	// « user reset » change le mot de passe et révoque les sessions du compte seulement ;
	// « sessions revoke-all » celles de tout le monde.
	sa, sb := h.session(a), h.session(b)
	if o, err := run("", "user", "reset", "alice"); err != nil || !strings.Contains(o, "sessions revoked") {
		t.Fatalf("reset : %v %s", err, o)
	}
	h.expect(http.StatusUnauthorized, sa, "GET", "/api/state", nil)
	h.expect(http.StatusOK, sb, "GET", "/api/state", nil)
	if u, _ := userByName(h.db, "alice"); verifyPassword(u.PasswordHash, testPassword) {
		t.Fatal("mot de passe inchangé")
	}
	run("", "sessions", "revoke-all")
	h.expect(http.StatusUnauthorized, sb, "GET", "/api/state", nil)

	// Invitation admin depuis la ligne de commande.
	var out bytes.Buffer
	if err := inviteCommand(&out, h.db, testOrigin, true); err != nil {
		t.Fatal(err)
	}
	m := linkRe.FindStringSubmatch(out.String())
	if m == nil || !strings.Contains(out.String(), testOrigin+"/invite/") {
		t.Fatalf("sortie : %s", out.String())
	}
	if w := h.useLink(m[1], "dave", testPassword); w.Code != http.StatusSeeOther || !isAdmin(t, h.db, "dave") {
		t.Fatalf("invitation : %d", w.Code)
	}
}
