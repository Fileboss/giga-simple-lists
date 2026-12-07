package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckOrigin(t *testing.T) {
	useLang(t, "en")
	for _, c := range []struct {
		origin   string
		insecure bool
		ok       bool
	}{
		{"https://lists.example.com", false, true},
		{"https://lists.example.com:8443", false, true},
		{"https://lists.example.com", true, false}, // l'option retirerait Secure à une instance HTTPS
		{"http://localhost:5240", false, true},
		{"http://192.168.1.10:5240", false, false}, // la connexion échouerait : on refuse de démarrer
		{"http://192.168.1.10:5240", true, true},
		{"http://localhost.lan:5240", false, false}, // pas localhost : l'option est nécessaire
		{"", true, false},
		{"http://", true, false},
		{"ftp://lists.example.com", true, false},
		{"https://lists.example.com/app", false, false}, // un chemin : l'Origin des navigateurs n'est jamais égal
		{"https://lists.example.com?x", false, false},
		{"https://user@lists.example.com", false, false},
	} {
		if err := checkOrigin(config{Origin: c.origin, InsecureHTTP: c.insecure}); (err == nil) != c.ok {
			t.Errorf("%q insecure=%v : %v", c.origin, c.insecure, err)
		}
	}
}

// Avec LISTES_INSECURE_HTTP sur une origine http://, toute la boucle fonctionne : cookies
// sans Secure ni préfixe __Host- (refusés en HTTP simple), mêmes défenses CSRF.
func TestInsecureHTTPLogin(t *testing.T) {
	const origin = "http://192.168.1.10:5240"
	h := newHarness(t, func(c *config) { c.Origin, c.InsecureHTTP = origin, true })
	h.addUser("alice")
	c := h.csrfCookie("/login")
	v := url.Values{"csrf": {c.Value}, "name": {"alice"}, "password": {testPassword}}
	if c.Name != "listes_login" || c.Secure {
		t.Fatalf("cookie de connexion : %+v", c)
	}
	if w := h.serve(formReq("/login", "http://evil.example", v, c)); w.Code != http.StatusForbidden {
		t.Fatalf("autre origine : %d", w.Code)
	}
	w := h.serve(formReq("/login", origin, v, c))
	sess := cookie(w, "listes_session")
	if w.Code != http.StatusSeeOther || sess == nil || sess.Secure || !sess.HttpOnly {
		t.Fatalf("connexion : %d %v", w.Code, w.Result().Cookies())
	}
	state := func(c *http.Cookie) int {
		req := httptest.NewRequest("GET", "/api/state", nil)
		req.AddCookie(c)
		return h.serve(req).Code
	}
	// Le cookie sécurisé n'est pas lu dans ce mode.
	if state(sess) != http.StatusOK || state(&http.Cookie{Name: sessionCookie, Value: sess.Value}) != http.StatusUnauthorized {
		t.Fatal("cookie de session lu sous le mauvais nom")
	}
}

// Sauvegarde : une base complète, ouvrable telle quelle, à côté de la base pour un chemin
// relatif (/ est en lecture seule dans l'image), jamais par-dessus un fichier existant.
// La source est ouverte telle quelle : jamais créée, jamais migrée.
func TestBackup(t *testing.T) {
	h := newHarness(t)
	l := h.createList(h.session(h.addUser("alice")), "Courses")
	var out strings.Builder
	dbPath := filepath.Join(h.dir, "listes.db")
	if err := backup(&out, h.db, dbPath, ""); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(h.dir, "listes-backup-*.db"))
	if len(matches) != 1 || !strings.Contains(out.String(), matches[0]) {
		t.Fatalf("copie : %v, sortie %q", matches, out.String())
	}
	cp, err := openDB(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	defer cp.Close()
	var name string
	if err := cp.QueryRow(`SELECT name FROM lists WHERE id = ?`, l.ID).Scan(&name); err != nil || name != "Courses" {
		t.Fatalf("copie : %q %v", name, err)
	}
	dest := filepath.Join(h.dir, "existant.db")
	os.WriteFile(dest, []byte("à garder"), 0o600)
	if err := backup(&out, h.db, dbPath, dest); err == nil {
		t.Fatal("fichier existant écrasé")
	}
	if b, _ := os.ReadFile(dest); string(b) != "à garder" {
		t.Fatal("fichier existant modifié")
	}
	if err := backup(&out, h.db, dbPath, "jour.db"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "jour.db")); err != nil {
		t.Fatal(err)
	}

	other := t.TempDir()
	missing := filepath.Join(other, "absente.db")
	if _, err := openBackupSource(missing); err == nil {
		t.Fatal("base absente acceptée")
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("base vide créée")
	}
	oldPath := filepath.Join(other, "ancienne.db")
	db, _ := sql.Open("sqlite", "file:"+oldPath)
	if _, err := db.Exec(`CREATE TABLE t (x); PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	src, err := openBackupSource(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	var v int
	if err := backup(io.Discard, src, oldPath, ""); err != nil || src.QueryRow(`PRAGMA user_version`).Scan(&v) != nil || v != 1 {
		t.Fatalf("source migrée (version %d) ou copie impossible : %v", v, err)
	}
}
