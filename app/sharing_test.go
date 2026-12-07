package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Partage avec des comptes précis : seuls les membres voient la liste et en modifient les
// éléments ; le partage reste au propriétaire. « shared » et « members » s'excluent.
func TestShareWithMembers(t *testing.T) {
	h := newHarness(t)
	alice := h.session(h.addUser("alice"))
	bobUser := h.addUser("bob")
	bob, carol := h.session(bobUser), h.session(h.addUser("carol"))
	l := h.createList(alice, "Courses des parents")
	it := h.createItem(alice, l.ID, "lait")
	patch := func(body map[string]any) (after List) {
		t.Helper()
		h.mustDo(alice, "PATCH", "/api/lists/"+l.ID, body, &after)
		return after
	}

	// Doublons, soi-même et compte inconnu (supprimé entre-temps) : ignorés.
	if after := patch(map[string]any{"members": []string{bobUser.ID, alice.User.ID, bobUser.ID, newID()}}); len(after.Members) != 1 ||
		after.Members[0].ID != bobUser.ID || after.Members[0].Name != "bob" || after.Shared {
		t.Fatalf("membres : %+v", after.Members)
	}
	if !hasList(h.state(bob), l.ID) || hasList(h.state(carol), l.ID) {
		t.Fatal("visibilité")
	}
	h.expect(http.StatusOK, bob, "PATCH", "/api/items/"+it.ID, map[string]any{"checked": true})
	h.expect(http.StatusNotFound, carol, "PATCH", "/api/items/"+it.ID, map[string]any{"checked": true})
	h.expect(http.StatusForbidden, bob, "PATCH", "/api/lists/"+l.ID, map[string]any{"members": []string{}})
	h.expect(http.StatusForbidden, bob, "POST", "/api/lists/"+l.ID+"/public-link", nil)
	h.expect(http.StatusBadRequest, alice, "PATCH", "/api/lists/"+l.ID, map[string]any{"members": []string{"pas-un-id"}})

	// Les autres comptes, pour le panneau de partage : sans soi-même.
	var acc []member
	h.mustDo(alice, "GET", "/api/accounts", nil, &acc)
	if len(acc) != 2 || acc[0].Name != "bob" || acc[1].Name != "carol" {
		t.Fatalf("comptes : %+v", acc)
	}

	// « shared » seul (client de la version précédente, file hors ligne) efface les membres ;
	// des membres sans « shared » rendent la liste partagée avec ces comptes seulement.
	if after := patch(map[string]any{"shared": false}); len(after.Members) != 0 || hasList(h.state(bob), l.ID) {
		t.Fatalf("shared:false : membres %+v", after.Members)
	}
	if after := patch(map[string]any{"shared": true, "members": []string{bobUser.ID}}); len(after.Members) != 0 || !after.Shared {
		t.Fatalf("shared:true : membres %+v", after.Members)
	}
	if after := patch(map[string]any{"members": []string{bobUser.ID}}); after.Shared || len(after.Members) != 1 {
		t.Fatalf("members seul : %+v", after)
	}
}

// publicLink : le propriétaire crée le lien ; renvoie le jeton.
func (h *harness) publicLink(s *testSession, listID string) string {
	h.t.Helper()
	var res publicLinkResponse
	h.mustDo(s, "POST", "/api/lists/"+listID+"/public-link", nil, &res)
	token, ok := strings.CutPrefix(res.URL, testOrigin+"/s/")
	if !ok || !publicTokenRe.MatchString(token) {
		h.t.Fatalf("lien : %q", res.URL)
	}
	return token
}

// Lien public : cocher seulement, rien sur les comptes ni le partage ; remplacé ou
// révoqué, l'ancien lien ne mène plus nulle part.
func TestPublicLink(t *testing.T) {
	h := newHarness(t)
	alice := h.session(h.addUser("alice"))
	l := h.createList(alice, "Courses")
	milk := h.createItem(alice, l.ID, "lait")
	var cat Item
	h.mustDo(alice, "POST", "/api/lists/"+l.ID+"/items", map[string]any{"text": "Frais", "category": true}, &cat)
	other := h.createItem(alice, h.createList(alice, "Privée").ID, "secret")

	if w := h.do(nil, "GET", "/s/"+strings.Repeat("a", 43), nil); w.Code != http.StatusNotFound {
		t.Fatalf("jeton inconnu : %d", w.Code)
	}
	token := h.publicLink(alice, l.ID)
	w := h.do(nil, "GET", "/s/"+token, nil)
	if w.Code != http.StatusOK || w.Header().Get("X-Robots-Tag") == "" || w.Header().Get("Referrer-Policy") != "same-origin" {
		t.Fatalf("page : %d %v", w.Code, w.Header())
	}
	// Le nom du propriétaire est son identifiant de connexion : ni la page ni l'état ne le donnent.
	st := h.do(nil, "GET", "/s/"+token+"/state", nil).Body.String()
	if strings.Contains(w.Body.String(), "alice") {
		t.Error("page publique : nom du propriétaire présent")
	}
	for _, leak := range []string{alice.User.ID, "alice", "owner", "members", "shared", "public"} {
		if strings.Contains(st, leak) {
			t.Errorf("lien public : %q présent", leak)
		}
	}

	check := func(itemID string, body any) int { return h.do(nil, "POST", "/s/"+token+"/items/"+itemID, body).Code }
	if c := check(milk.ID, map[string]any{"checked": true}); c != http.StatusOK || h.order(alice) != "lait✓Frais" {
		t.Fatalf("cocher : %d %s", c, h.order(alice))
	}
	for _, c := range []struct {
		id   string
		body map[string]any
		code int
	}{
		{milk.ID, map[string]any{"text": "bière"}, http.StatusBadRequest},
		{cat.ID, map[string]any{"checked": true}, http.StatusBadRequest},
		{other.ID, map[string]any{"checked": true}, http.StatusNotFound},
	} {
		if got := check(c.id, c.body); got != c.code {
			t.Errorf("%v : %d", c.body, got)
		}
	}
	for _, r := range []struct{ method, path string }{
		{"POST", "/s/" + token + "/items/" + milk.ID + "/move"},
		{"DELETE", "/s/" + token + "/items/" + milk.ID},
		{"PATCH", "/s/" + token},
	} {
		if c := h.do(nil, r.method, r.path, map[string]any{}).Code; c != http.StatusNotFound && c != http.StatusMethodNotAllowed {
			t.Errorf("%s %s : %d", r.method, r.path, c)
		}
	}
	req := h.req(nil, "POST", "/s/"+token+"/items/"+milk.ID, `{"checked":false}`)
	req.Header.Set("Origin", "https://evil.example")
	if w := h.serve(req); w.Code != http.StatusForbidden {
		t.Fatalf("autre origine : %d", w.Code)
	}

	newToken := h.publicLink(alice, l.ID)
	if h.do(nil, "GET", "/s/"+token+"/state", nil).Code != http.StatusNotFound || h.do(nil, "GET", "/s/"+newToken+"/state", nil).Code != http.StatusOK {
		t.Fatal("remplacement du lien")
	}
	var link publicLinkResponse
	if h.mustDo(alice, "GET", "/api/lists/"+l.ID+"/public-link", nil, &link); link.URL != publicURL(testOrigin, newToken) {
		t.Fatalf("lien relu : %q", link.URL)
	}
	h.expect(http.StatusNoContent, alice, "DELETE", "/api/lists/"+l.ID+"/public-link", nil)
	if h.do(nil, "GET", "/s/"+newToken+"/state", nil).Code != http.StatusNotFound {
		t.Fatal("lien révoqué encore valable")
	}
}

// Flux du lien public : les éléments, le nom ; rien sur les comptes ni les autres listes.
// Le lien remplacé coupe le flux ; la liste supprimée est annoncée.
func TestPublicEvents(t *testing.T) {
	h := newHarness(t)
	alice := h.session(h.addUser("alice"))
	l := h.createList(alice, "Courses")
	it := h.createItem(alice, l.ID, "lait")
	token := h.publicLink(alice, l.ID)
	srv := httptest.NewServer(h.app.routes())
	t.Cleanup(srv.Close) // après la fermeture des flux
	pub := openPublicSSE(t, srv.URL, token)

	h.expect(http.StatusOK, alice, "PATCH", "/api/items/"+it.ID, map[string]any{"checked": true})
	if ev := pub.next(t); ev.Name != evItem || !strings.Contains(ev.Data, `"checked":true`) {
		t.Fatalf("élément : %s %s", ev.Name, ev.Data)
	}
	h.expect(http.StatusOK, alice, "PATCH", "/api/lists/"+l.ID, map[string]any{"name": "Courses du samedi"})
	if ev := pub.next(t); ev.Name != evList || !strings.Contains(ev.Data, "Courses du samedi") || strings.Contains(ev.Data, alice.User.ID) || strings.Contains(ev.Data, "shared") {
		t.Fatalf("liste : %s %s", ev.Name, ev.Data)
	}
	h.createItem(alice, h.createList(alice, "Autre").ID, "x")
	pub.none(t)

	token = h.publicLink(alice, l.ID)
	pub.waitClosed(t, "ancien lien")
	pub = openPublicSSE(t, srv.URL, token)
	h.expect(http.StatusNoContent, alice, "DELETE", "/api/lists/"+l.ID, nil)
	if ev := pub.next(t); ev.Name != evListRemoved {
		t.Fatalf("suppression : %s %s", ev.Name, ev.Data)
	}
}

// Visiteurs anonymes : écritures limitées par minute, flux plafonnés par IP puis par lien,
// sans priver les autres liens ni les comptes. Un limiteur plein refuse les nouvelles clés.
func TestPublicLimits(t *testing.T) {
	h := newHarness(t)
	alice := h.session(h.addUser("alice"))
	l := h.createList(alice, "Courses")
	it := h.createItem(alice, l.ID, "lait")
	token := h.publicLink(alice, l.ID)
	freezeTime(t)
	for i := 0; i <= publicWritesPerMinute; i++ {
		want := http.StatusOK
		if i == publicWritesPerMinute {
			want = http.StatusTooManyRequests
		}
		if c := h.do(nil, "POST", "/s/"+token+"/items/"+it.ID, map[string]any{"checked": i%2 == 0}).Code; c != want {
			t.Fatalf("écriture %d : %d", i, c)
		}
	}

	for i := 0; i < maxPublicStreamsPerIP; i++ {
		if h.app.hub.subscribePublic(l.ID, "198.51.100.1") == nil {
			t.Fatal("flux refusé sous le plafond")
		}
	}
	if h.app.hub.subscribePublic(l.ID, "198.51.100.1") != nil {
		t.Fatal("plafond par IP dépassé")
	}
	for i := maxPublicStreamsPerIP; i < maxPublicStreamsPerList; i++ {
		if h.app.hub.subscribePublic(l.ID, fmt.Sprintf("2001:db8:%x::1/64", i)) == nil {
			t.Fatal("flux refusé sous le plafond par lien")
		}
	}
	if h.app.hub.subscribePublic(l.ID, "2001:db8:ffff::/64") != nil {
		t.Fatal("plafond par lien dépassé")
	}
	if h.app.hub.subscribePublic("autre-liste", "2001:db8:ffff::/64") == nil || h.app.hub.subscribe(alice.User.ID, []byte("session")) == nil {
		t.Fatal("un lien saturé a privé un autre lien ou un compte")
	}

	rl := rateLimiter{counts: map[string]int{}}
	for i := 0; i < maxRateKeys; i++ {
		rl.allow(fmt.Sprint(i), 2)
	}
	rl.allow("0", 2)
	if rl.allow("nouvelle", 2) || rl.allow("0", 2) {
		t.Fatal("limiteur plein : nouvelle clé acceptée ou compteur remis à zéro")
	}
}
