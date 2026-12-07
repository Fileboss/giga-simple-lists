package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// CSRF de l'API : Origin exacte, Sec-Fetch-Site, jeton de la session. Un jeton refusé
// (périmé : session changée dans un autre onglet) porte le code "csrf", pour qu'app.js
// recharge la page au lieu d'abandonner la modification ; pas une mauvaise origine.
func TestCSRFOriginAndToken(t *testing.T) {
	h := newHarness(t)
	s := h.session(h.addUser("alice"))
	other := h.session(h.addUser("bob"))
	for _, c := range []struct {
		name    string
		tweak   func(*http.Request)
		code    int
		errCode string
	}{
		{"requête légitime", func(*http.Request) {}, http.StatusOK, ""},
		{"Sec-Fetch-Site absent (ancien navigateur)", func(r *http.Request) { r.Header.Del("Sec-Fetch-Site") }, http.StatusOK, ""},
		{"Origin absent", func(r *http.Request) { r.Header.Del("Origin") }, http.StatusForbidden, ""},
		{"Origin étranger", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, http.StatusForbidden, ""},
		{"Origin null", func(r *http.Request) { r.Header.Set("Origin", "null") }, http.StatusForbidden, ""},
		{"Origin sous-domaine", func(r *http.Request) { r.Header.Set("Origin", "https://x.listes.test") }, http.StatusForbidden, ""},
		{"Sec-Fetch-Site cross-site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, http.StatusForbidden, ""},
		{"Sec-Fetch-Site same-site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }, http.StatusForbidden, ""},
		{"jeton absent", func(r *http.Request) { r.Header.Del("X-CSRF-Token") }, http.StatusForbidden, "csrf"},
		{"jeton faux", func(r *http.Request) { r.Header.Set("X-CSRF-Token", "ancien") }, http.StatusForbidden, "csrf"},
		{"jeton d'une autre session", func(r *http.Request) { r.Header.Set("X-CSRF-Token", other.CSRF) }, http.StatusForbidden, "csrf"},
	} {
		req := h.req(s, "POST", "/api/lists", map[string]any{"name": "x"})
		c.tweak(req)
		w := h.serve(req)
		var e apiError
		json.Unmarshal(w.Body.Bytes(), &e)
		if w.Code != c.code || e.Code != c.errCode {
			t.Errorf("%s : attendu %d %q, obtenu %d %q", c.name, c.code, c.errCode, w.Code, e.Code)
		}
	}
}

// CSRF du formulaire de connexion. Envoyé depuis une autre adresse que LISTES_ORIGIN
// (http://<ip>:5240 au lieu de l'URL publique), le message le dit, au lieu de « page
// expirée », sans donner l'adresse configurée au visiteur.
func TestCSRFLogin(t *testing.T) {
	useLang(t, "en")
	h := newHarness(t)
	h.addUser("alice")
	c := h.csrfCookie("/login")
	post := func(origin string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		return h.serve(formReq("/login", origin, map[string][]string{"csrf": {c.Value}, "name": {"alice"}, "password": {testPassword}}, cookies...))
	}
	if w := post("", c); w.Code != http.StatusForbidden {
		t.Fatalf("Origin absent : %d", w.Code)
	}
	if w := post(testOrigin); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), T("login.expired")) {
		t.Fatalf("cookie CSRF absent : %d %s", w.Code, w.Body.String())
	}
	w := post("http://192.168.1.10:5240", c)
	if body := w.Body.String(); w.Code != http.StatusForbidden || !strings.Contains(body, "LISTES_ORIGIN") || strings.Contains(body, testOrigin) {
		t.Fatalf("autre origine : %d %s", w.Code, body)
	}
	if w := post(testOrigin, c); w.Code != http.StatusSeeOther {
		t.Fatalf("formulaire légitime : %d", w.Code)
	}
}

// X-Forwarded-For n'est lu que depuis un relais de confiance, et seulement sa dernière valeur.
func TestClientIP(t *testing.T) {
	trusted := []string{"127.0.0.1", "172.29.52.1"}
	for _, c := range []struct{ remote, xff, want string }{
		{"127.0.0.1:1234", "198.51.100.7", "198.51.100.7"},
		{"127.0.0.1:1234", "10.0.0.1, 198.51.100.7", "198.51.100.7"}, // dernière valeur : celle du reverse proxy
		{"127.0.0.1:1234", "", "127.0.0.1"},
		{"127.0.0.1:1234", "pas-une-ip", "127.0.0.1"},
		{"127.0.0.1:1234", "2001:db8::1", "2001:db8::1"},
		{"172.29.52.1:1234", "198.51.100.7", "198.51.100.7"}, // passerelle Docker déclarée
		{"203.0.113.9:1234", "198.51.100.7", "203.0.113.9"},  // client direct : IP forgée ignorée
		{"[::1]:1234", "198.51.100.7", "::1"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		r.Header.Set("X-Forwarded-For", c.xff)
		if got := clientIP(r, trusted); got != c.want {
			t.Errorf("%s + %q : %s, attendu %s", c.remote, c.xff, got, c.want)
		}
	}
	t.Setenv("LISTES_TRUSTED_PROXIES", "")
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "172.29.52.1:1"
	r.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := clientIP(r, loadConfig().TrustedProxies); got != "172.29.52.1" {
		t.Errorf("par défaut, seul 127.0.0.1 est de confiance : %s", got)
	}
}

func TestSizeLimits(t *testing.T) {
	h := newHarness(t)
	s := h.session(h.addUser("alice"))
	l := h.createList(s, "L")
	items, list := "/api/lists/"+l.ID+"/items", "/api/lists/"+l.ID
	it := h.createItem(s, l.ID, "ok")
	for _, c := range []struct {
		code         int
		method, path string
		body         any
	}{
		{http.StatusOK, "POST", items, map[string]any{"text": strings.Repeat("é", maxItemText)}},
		{http.StatusBadRequest, "POST", items, map[string]any{"text": strings.Repeat("é", maxItemText+1)}},
		{http.StatusBadRequest, "POST", items, map[string]any{"text": "   "}},
		{http.StatusBadRequest, "PATCH", "/api/items/" + it.ID, map[string]any{"text": strings.Repeat("a", maxItemText+1)}},
		{http.StatusOK, "PATCH", list, map[string]any{"name": strings.Repeat("ü", maxListName)}},
		{http.StatusBadRequest, "PATCH", list, map[string]any{"name": strings.Repeat("ü", maxListName+1)}},
		{http.StatusBadRequest, "POST", "/api/lists", map[string]any{"name": strings.Repeat("a", maxListName+1)}},
		{http.StatusBadRequest, "PATCH", list, map[string]any{"name": ""}},
		{http.StatusBadRequest, "PATCH", list, map[string]any{"color": "#ff0000"}},
		{http.StatusRequestEntityTooLarge, "POST", items, `{"text":"` + strings.Repeat("a", maxBodyBytes) + `"}`},
		// JSON strict : champ inconnu (un list_id envoyé par le client, par exemple), deux objets, pas du JSON.
		{http.StatusBadRequest, "PATCH", "/api/items/" + it.ID, `{"checked":true,"list_id":"x"}`},
		{http.StatusBadRequest, "POST", items, `{"text":"a"}{"text":"b"}`},
		{http.StatusBadRequest, "POST", items, `pas du json`},
	} {
		h.expect(c.code, s, c.method, c.path, c.body)
	}
	req := h.req(s, "POST", items, `{"text":"a"}`)
	req.Header.Set("Content-Type", "text/plain")
	if w := h.serve(req); w.Code != http.StatusBadRequest {
		t.Fatalf("Content-Type text/plain accepté : %d", w.Code)
	}
	if clean := h.createItem(s, l.ID, "a\nb\u0000c"); clean.Text != "a b c" {
		t.Fatalf("caractères de contrôle : %q", clean.Text)
	}
}

// 2 000 éléments par liste, 200 listes par compte (insérés directement, le suivant par l'API).
func TestCountLimits(t *testing.T) {
	h := newHarness(t)
	s := h.session(h.addUser("alice"))
	l := h.createList(s, "L")
	tx, _ := h.db.Begin()
	for i := 0; i < maxItemsPerList; i++ {
		tx.Exec(`INSERT INTO items (id, list_id, text, position, updated_at) VALUES (?, ?, 'x', ?, 0)`, newID(), l.ID, i)
	}
	for i := 1; i < maxListsPerUser; i++ {
		tx.Exec(`INSERT INTO lists (id, owner_id, name, color, position, created_at, updated_at) VALUES (?, ?, 'x', 'jaune', ?, 0, 0)`, newID(), s.User.ID, i+1)
	}
	tx.Commit()
	h.expect(http.StatusConflict, s, "POST", "/api/lists/"+l.ID+"/items", map[string]any{"text": "de trop"})
	h.expect(http.StatusConflict, s, "POST", "/api/lists", map[string]any{"name": "de trop"})
	h.createList(h.session(h.addUser("bob")), "ok") // la limite est par compte
}

func TestSecurityHeaders(t *testing.T) {
	h := newHarness(t)
	s := h.session(h.addUser("alice"))
	want := map[string]string{
		"Content-Security-Policy":      "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; manifest-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
		"Cross-Origin-Opener-Policy":   "same-origin",
		"Cross-Origin-Resource-Policy": "same-origin",
		"X-Frame-Options":              "DENY",
	}
	for _, path := range []string{"/", "/api/state", "/login", "/static/app.js", "/nope"} {
		w := h.do(s, "GET", path, nil)
		for k, v := range want {
			if got := w.Header().Get(k); got != v {
				t.Errorf("%s %s : %q", path, k, got)
			}
		}
		// Tout est refusé, sauf le partage natif (bouton « Envoyer le lien » du lien public).
		pp := w.Header().Get("Permissions-Policy")
		if !strings.Contains(pp, "camera=()") || !strings.Contains(pp, "geolocation=()") ||
			strings.Contains(strings.Replace(pp, "web-share=(self)", "", 1), "self") {
			t.Errorf("%s Permissions-Policy : %q", path, pp)
		}
		if cc := w.Header().Get("Cache-Control"); path != "/static/app.js" && path != "/nope" && cc != "no-store" {
			t.Errorf("%s Cache-Control : %q", path, cc)
		}
	}
	// Service worker servi à la racine (portée « / »), revalidé à chaque fois.
	sw := h.do(nil, "GET", "/sw.js", nil)
	if sw.Code != 200 || !strings.HasPrefix(sw.Header().Get("Content-Type"), "text/javascript") || sw.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("sw.js : %d %s %s", sw.Code, sw.Header().Get("Content-Type"), sw.Header().Get("Cache-Control"))
	}
	if m := h.do(nil, "GET", "/manifest.webmanifest", nil); m.Header().Get("Content-Type") != "application/manifest+json" {
		t.Errorf("manifeste : %s", m.Header().Get("Content-Type"))
	}
	// Non connecté : redirection vers /login, et l'API répond 401.
	if w := h.do(nil, "GET", "/", nil); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Errorf("/ sans session : %d", w.Code)
	}
	h.expect(http.StatusUnauthorized, nil, "GET", "/api/state", nil)
	h.expect(http.StatusOK, nil, "GET", "/healthz", nil)
}

// Aucun script ni style inline (la CSP les bloquerait), pas d'alert()/confirm(), pas
// d'innerHTML. Seule exception : un bloc de données JSON (type="application/json").
// Les noms d'événements SSE, dupliqués dans app.js, y sont tous.
func TestStaticFiles(t *testing.T) {
	scripts := regexp.MustCompile(`<script(\s[^>]*)?>\s*[^<\s]`)
	fs.WalkDir(templatesFS, ".", func(p string, d fs.DirEntry, err error) error {
		if d.IsDir() {
			return nil
		}
		b, _ := templatesFS.ReadFile(p)
		s := string(b)
		inline := strings.Contains(s, "<style") || strings.Contains(s, "style=") || strings.Contains(s, "javascript:") || regexp.MustCompile(`\son[a-z]+=`).MatchString(s)
		for _, m := range scripts.FindAllStringSubmatch(s, -1) {
			inline = inline || !strings.Contains(m[1], `type="application/json"`)
		}
		if inline {
			t.Errorf("%s : code inline", p)
		}
		return nil
	})
	b, _ := staticFS.ReadFile("web/static/app.js")
	js := string(b)
	// Le CSSOM (el.style.transform) est permis par la CSP ; les attributs style inline non.
	for _, bad := range []string{"alert(", "confirm(", "prompt(", "innerHTML", "outerHTML", "eval(", "new Function", "document.write", "setAttribute('style'", "cssText", "style="} {
		if strings.Contains(js, bad) {
			t.Errorf("app.js contient %s", bad)
		}
	}
	for _, n := range []string{evList, evListRemoved, evItem, evItemRemoved, evItemsRemoved, evItemsMoved, reasonUnshared} {
		if !strings.Contains(js, "'"+n+"'") {
			t.Errorf("app.js : événement %q absent", n)
		}
	}
}

// Couleurs : contraste du texte ≥ 7:1, du gris des cochés ≥ 4,5:1 ; app.css et
// check-dark.svg reprennent exactement les valeurs de colors.go.
func TestColorContrast(t *testing.T) {
	lum := func(hex string) float64 {
		v, _ := strconv.ParseUint(strings.TrimPrefix(hex, "#"), 16, 32)
		ch := func(c uint64) float64 {
			s := float64(c) / 255
			if s <= 0.04045 {
				return s / 12.92
			}
			return math.Pow((s+0.055)/1.055, 2.4)
		}
		return 0.2126*ch(v>>16&0xff) + 0.7152*ch(v>>8&0xff) + 0.0722*ch(v&0xff)
	}
	contrast := func(a, b string) float64 {
		la, lb := lum(a), lum(b)
		return (max(la, lb) + 0.05) / (min(la, lb) + 0.05)
	}
	b, _ := staticFS.ReadFile("web/static/app.css")
	css := string(b)
	dark := css[strings.Index(css, "@media (prefers-color-scheme: dark)"):]
	if len(colors) != 8 {
		t.Fatalf("%d couleurs", len(colors))
	}
	var rules, darkRules []string
	for _, c := range colors {
		for _, bg := range []string{c.Hex, c.Deep} {
			if contrast("#000000", bg) < 7 || contrast(inkColor, bg) < 7 || contrast(checkedGray, bg) < 4.5 {
				t.Errorf("%s %s : contraste insuffisant", c.Key, bg)
			}
		}
		if contrast(darkCheckMark, c.DarkAccent) < 4.5 {
			t.Errorf("%s %s (sombre) : coche peu contrastée", c.Key, c.DarkAccent)
		}
		rules = append(rules, fmt.Sprintf(".c-%s { background-color: %s; --tint: %s; --deep: %s; }", c.Key, c.Hex, c.Hex, c.Deep))
		darkRules = append(darkRules, fmt.Sprintf(".c-%s { background-color: %s; --list-accent: %s; }", c.Key, c.DarkAccent, c.DarkAccent))
	}
	if contrast(darkInkColor, darkCategory) < 7 || contrast(darkCheckedGray, darkCategory) < 4.5 {
		t.Error("catégories en mode sombre : contraste insuffisant")
	}
	for _, r := range append(rules, "--ink: "+inkColor+";", "--muted: "+checkedGray+";") {
		if !strings.Contains(css, r) {
			t.Errorf("app.css : %q absent", r)
		}
	}
	for _, r := range append(darkRules, "--tint: "+darkCategory+";", "--ink: "+darkInkColor+";", "--muted: "+darkCheckedGray+";") {
		if !strings.Contains(dark, r) {
			t.Errorf("app.css, mode sombre : %q absent", r)
		}
	}
	if svg, _ := staticFS.ReadFile("web/static/check-dark.svg"); !strings.Contains(string(svg), darkCheckMark) {
		t.Error("check-dark.svg : couleur de coche différente de colors.go")
	}
}

// SSE : survit aux timeouts du serveur ; nombre de flux limité ; coupé au battement suivant
// quand la session disparaît (révoquée par la ligne de commande, autre processus).
func TestSSESurvivesServerTimeoutsAndLimits(t *testing.T) {
	h := newHarness(t)
	h.app.heartbeat = 100 * time.Millisecond
	srv := httptest.NewUnstartedServer(h.app.routes())
	srv.Config.ReadTimeout = 300 * time.Millisecond
	srv.Config.WriteTimeout = 300 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)
	s := h.session(h.addUser("alice"))

	ev := openSSE(t, srv.URL, s)
	time.Sleep(time.Second) // bien au-delà des timeouts
	h.createList(s, "après une seconde")
	if e := ev.next(t); e.Name != evList {
		t.Fatalf("événement : %v", e)
	}
	for i := 1; i < maxStreamsPerSession; i++ {
		openSSE(t, srv.URL, s)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/api/events", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: s.Token})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("flux de trop : %d", resp.StatusCode)
	}
	h.db.Exec(`DELETE FROM sessions`)
	ev.waitClosed(t, "session révoquée")
}

// Migrations : appliquées une fois, sans perte depuis une base ancienne (TOTP supprimé en
// 002 ; en 004, le plus ancien compte devient admin et les sessions restent valides).
func TestMigrations(t *testing.T) {
	dir := t.TempDir()
	old, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "listes.db"))
	if err != nil {
		t.Fatal(err)
	}
	m1, _ := migrationsFS.ReadFile("migrations/001_init.sql")
	if _, err := old.Exec(string(m1) + `; PRAGMA user_version = 1;
		INSERT INTO users (id, name, password_hash, totp_secret, totp_last_step, created_at) VALUES ('u2', 'zoe', 'h', 'SECRET', 5, 2000);
		INSERT INTO users (id, name, password_hash, totp_secret, totp_last_step, created_at) VALUES ('u1', 'alice', 'h', 'SECRET', 5, 1000);
		INSERT INTO sessions (token_hash, user_id, csrf_token, created_at, last_seen_at) VALUES (x'00', 'u1', 'c', 0, 0);`); err != nil {
		t.Fatal(err)
	}
	old.Close()
	h := newHarnessAt(t, dir)
	var mode string
	var fk, v, pages, sessions, totp int
	h.db.QueryRow("PRAGMA journal_mode").Scan(&mode)
	h.db.QueryRow("PRAGMA foreign_keys").Scan(&fk)
	h.db.QueryRow("PRAGMA max_page_count").Scan(&pages)
	h.db.QueryRow(`SELECT count(*) FROM sessions`).Scan(&sessions)
	h.db.QueryRow(`SELECT count(*) FROM pragma_table_info('users') WHERE name LIKE 'totp%'`).Scan(&totp)
	if mode != "wal" || fk != 1 || pages != dbMaxPages || sessions != 1 || totp != 0 {
		t.Fatalf("journal_mode=%s foreign_keys=%d max_page_count=%d sessions=%d totp=%d", mode, fk, pages, sessions, totp)
	}
	if u, err := userByName(h.db, "alice"); err != nil || u.PasswordHash != "h" || !isAdmin(t, h.db, "alice") || isAdmin(t, h.db, "zoe") {
		t.Fatalf("comptes après migration : %v", err)
	}
	// Réouverture : rien ne se rejoue.
	newHarnessAt(t, dir).db.QueryRow("PRAGMA user_version").Scan(&v)
	if v != 6 {
		t.Fatalf("user_version=%d", v)
	}
}

// Limite globale de la base : au-delà, les écritures sont refusées proprement (507), la
// lecture et la suppression continuent de marcher.
func TestDatabaseSizeLimit(t *testing.T) {
	saved := dbMaxPages
	dbMaxPages = 64 // 256 Kio
	t.Cleanup(func() { dbMaxPages = saved })
	h := newHarness(t)
	s := h.session(h.addUser("alice"))
	var last *httptest.ResponseRecorder
	for i := 0; i < 50 && (last == nil || last.Code == http.StatusOK); i++ {
		l := h.createList(s, fmt.Sprintf("L%d", i))
		for j := 0; j < 100 && (last == nil || last.Code == http.StatusOK); j++ {
			last = h.do(s, "POST", "/api/lists/"+l.ID+"/items", map[string]any{"text": strings.Repeat("x", maxItemText)})
		}
	}
	if last.Code != http.StatusInsufficientStorage || !strings.Contains(last.Body.String(), "Storage full") {
		t.Fatalf("limite non atteinte ou mauvaise réponse : %d %s", last.Code, last.Body.String())
	}
	st := h.state(s)
	h.expect(http.StatusNoContent, s, "DELETE", "/api/lists/"+st.Lists[0].ID, nil)
	h.expect(http.StatusOK, s, "POST", "/api/lists", map[string]any{"name": "après ménage"})
}

// Journal borné : un même message n'est écrit qu'une fois par minute.
func TestThrottledLog(t *testing.T) {
	msg := "test " + newID()
	if ok, _ := throttled(msg); !ok {
		t.Fatal("premier message non écrit")
	}
	for i := 0; i < 100; i++ {
		if ok, _ := throttled(msg); ok {
			t.Fatal("message répété écrit")
		}
	}
	logThrottle.Lock()
	logThrottle.last[msg] = time.Now().Add(-2 * logEvery)
	logThrottle.Unlock()
	if ok, skipped := throttled(msg); !ok || skipped != 100 {
		t.Fatalf("après une minute : ok=%v sautés=%d", ok, skipped)
	}
}
