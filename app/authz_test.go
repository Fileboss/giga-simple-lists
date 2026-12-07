package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A ne peut ni lire, ni modifier, ni supprimer les listes privées de B, même avec leurs
// identifiants ; un identifiant deviné reçoit la même réponse.
func TestPrivateListsInvisibleToOthers(t *testing.T) {
	h := newHarness(t)
	sa, sb := h.session(h.addUser("alice")), h.session(h.addUser("bob"))
	l := h.createList(sb, "Privée de Bob")
	it := h.createItem(sb, l.ID, "secret")

	if hasList(h.state(sa), l.ID) {
		t.Fatal("liste privée visible par un autre")
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"PATCH", "/api/lists/" + l.ID, map[string]any{"name": "piratée"}},
		{"PATCH", "/api/lists/" + l.ID, map[string]any{"shared": true}},
		{"DELETE", "/api/lists/" + l.ID, nil},
		{"POST", "/api/lists/" + l.ID + "/items", map[string]any{"text": "intrus"}},
		{"POST", "/api/lists/" + l.ID + "/clear-checked", map[string]any{}},
		{"POST", "/api/lists/" + l.ID + "/restore", map[string]any{"items": []map[string]any{{"nonce": newID(), "text": "intrus"}}}},
		{"POST", "/api/lists/" + l.ID + "/duplicate", map[string]any{"nonce": newID()}},
		{"POST", "/api/lists/" + l.ID + "/public-link", nil},
		{"PATCH", "/api/items/" + it.ID, map[string]any{"checked": true}},
		{"POST", "/api/items/" + it.ID + "/move", map[string]any{"before": ""}},
		{"DELETE", "/api/items/" + it.ID, nil},
		{"PATCH", "/api/lists/" + newID(), map[string]any{"name": "x"}},
		{"DELETE", "/api/items/" + newID(), nil},
		{"PATCH", "/api/lists/not-an-id", map[string]any{"name": "x"}},
	} {
		if w := h.expect(http.StatusNotFound, sa, c.method, c.path, c.body); w.Body.String() != "{\"error\":\"Not found.\"}\n" {
			t.Fatalf("%s %s : corps %q", c.method, c.path, w.Body.String())
		}
	}
	var name string
	var checked bool
	h.db.QueryRow(`SELECT name FROM lists WHERE id = ?`, l.ID).Scan(&name)
	h.db.QueryRow(`SELECT checked FROM items WHERE id = ?`, it.ID).Scan(&checked)
	if name != "Privée de Bob" || checked {
		t.Fatal("liste privée modifiée par un autre")
	}
}

// Identifiants dérivés du nonce : rejouer celui d'un autre ne donne accès à rien, renvoyer
// le sien (file hors ligne) est idempotent.
func TestReplayedIdentifiers(t *testing.T) {
	h := newHarness(t)
	sa, sb := h.session(h.addUser("alice")), h.session(h.addUser("bob"))
	nonce := "0123456789abcdef0123456789abcdef"
	var la, lb, again List
	h.mustDo(sb, "POST", "/api/lists", map[string]any{"nonce": nonce, "name": "B"}, &lb)
	h.mustDo(sa, "POST", "/api/lists", map[string]any{"nonce": nonce, "name": "A"}, &la)
	h.mustDo(sa, "POST", "/api/lists", map[string]any{"nonce": nonce, "name": "A"}, &again)
	if la.ID == lb.ID || la.OwnerID != sa.User.ID || again.ID != la.ID || len(h.state(sa).Lists) != 1 {
		t.Fatal("identifiant partagé entre comptes, ou renvoi non idempotent")
	}
	var i1, i2 Item
	h.mustDo(sb, "POST", "/api/lists/"+lb.ID+"/items", map[string]any{"nonce": nonce, "text": "x"}, &i1)
	h.mustDo(sb, "POST", "/api/lists/"+lb.ID+"/items", map[string]any{"nonce": nonce, "text": "x"}, &i2)
	if i1.ID != i2.ID {
		t.Fatal("renvoi d'élément non idempotent")
	}
	// Même nonce dans une autre liste : l'élément existe ailleurs.
	h.expect(http.StatusNotFound, sb, "POST", "/api/lists/"+h.createList(sb, "B2").ID+"/items", map[string]any{"nonce": nonce, "text": "x"})
	h.expect(http.StatusBadRequest, sb, "POST", "/api/lists", map[string]any{"nonce": "court"})
}

// Liste partagée : B la renomme et fait tout sur ses éléments, mais ni le partage, ni la
// couleur, ni la suppression. Redevenue privée, elle lui est aussitôt inaccessible.
func TestSharedListRights(t *testing.T) {
	h := newHarness(t)
	sa, sb := h.session(h.addUser("alice")), h.session(h.addUser("bob"))
	l := h.createList(sa, "Courses")
	it := h.createItem(sa, l.ID, "lait")
	h.mustDo(sa, "PATCH", "/api/lists/"+l.ID, map[string]any{"shared": true}, nil)
	if !hasList(h.state(sb), l.ID) {
		t.Fatal("liste partagée invisible")
	}
	h.expect(http.StatusForbidden, sb, "PATCH", "/api/lists/"+l.ID, map[string]any{"shared": false})
	h.expect(http.StatusForbidden, sb, "PATCH", "/api/lists/"+l.ID, map[string]any{"name": "x", "color": "rose"})
	h.expect(http.StatusForbidden, sb, "DELETE", "/api/lists/"+l.ID, nil)

	h.expect(http.StatusOK, sb, "PATCH", "/api/lists/"+l.ID, map[string]any{"name": "Courses de la semaine"})
	h.expect(http.StatusOK, sb, "PATCH", "/api/items/"+it.ID, map[string]any{"checked": true})
	h.expect(http.StatusOK, sb, "PATCH", "/api/items/"+it.ID, map[string]any{"text": "lait demi-écrémé"})
	added := h.createItem(sb, l.ID, "pain")
	h.expect(http.StatusOK, sb, "POST", "/api/items/"+added.ID+"/move", map[string]any{"before": it.ID})
	h.expect(http.StatusOK, sb, "POST", "/api/lists/"+l.ID+"/clear-checked", map[string]any{"ids": []string{it.ID}})
	var shared bool
	var color, name string
	h.db.QueryRow(`SELECT shared, color, name FROM lists WHERE id = ?`, l.ID).Scan(&shared, &color, &name)
	if !shared || color != colors[0].Key || name != "Courses de la semaine" {
		t.Fatalf("état inattendu : %v %s %s", shared, color, name)
	}

	h.mustDo(sa, "PATCH", "/api/lists/"+l.ID, map[string]any{"shared": false, "color": "rose"}, nil)
	if hasList(h.state(sb), l.ID) {
		t.Fatal("liste encore visible")
	}
	h.expect(http.StatusNotFound, sb, "PATCH", "/api/items/"+added.ID, map[string]any{"checked": false})
	h.expect(http.StatusNotFound, sb, "POST", "/api/lists/"+l.ID+"/items", map[string]any{"text": "x"})
	h.expect(http.StatusNoContent, sa, "DELETE", "/api/lists/"+l.ID, nil)
}

// Flux SSE filtré par destinataire : rien des listes privées des autres ; une liste partagée
// arrive avec ses éléments, puis seulement un retrait sans contenu quand elle redevient
// privée. De même pour un membre ajouté puis retiré, sans rien chez les autres comptes.
func TestSSEFilteredPerUser(t *testing.T) {
	h := newHarness(t)
	srv := httptest.NewServer(h.app.routes())
	t.Cleanup(srv.Close) // après la fermeture des flux (les Cleanup s'exécutent en ordre inverse)
	sa, sb := h.session(h.addUser("alice")), h.session(h.addUser("bob"))
	sc := h.session(h.addUser("carol"))
	evA, evB, evC := openSSE(t, srv.URL, sa), openSSE(t, srv.URL, sb), openSSE(t, srv.URL, sc)

	l := h.createList(sa, "Courses")
	if ev := evA.next(t); ev.Name != evList {
		t.Fatalf("A : %v", ev)
	}
	it := h.createItem(sa, l.ID, "lait")
	h.mustDo(sa, "PATCH", "/api/items/"+it.ID, map[string]any{"checked": true}, nil)
	evB.none(t)
	evC.none(t)

	start := time.Now()
	h.mustDo(sa, "PATCH", "/api/lists/"+l.ID, map[string]any{"shared": true}, nil)
	ev := evB.next(t)
	var got List
	json.Unmarshal([]byte(ev.Data), &got)
	if ev.Name != evList || got.ID != l.ID || len(got.Items) != 1 || time.Since(start) > time.Second {
		t.Fatalf("partage : %v", ev)
	}
	h.mustDo(sa, "PATCH", "/api/items/"+it.ID, map[string]any{"checked": false}, nil)
	if ev := evB.next(t); ev.Name != evItem {
		t.Fatalf("coche : %v", ev)
	}
	wantRemoved := func() {
		t.Helper()
		ev := evB.next(t)
		var rm map[string]any
		json.Unmarshal([]byte(ev.Data), &rm)
		if ev.Name != evListRemoved || len(rm) != 2 || rm["id"] != l.ID || rm["reason"] != reasonUnshared {
			t.Fatalf("retrait : %v", ev)
		}
	}
	h.mustDo(sa, "PATCH", "/api/lists/"+l.ID, map[string]any{"shared": false}, nil)
	wantRemoved()
	h.mustDo(sa, "PATCH", "/api/items/"+it.ID, map[string]any{"text": "lait entier"}, nil)
	evB.none(t)
	for len(evC.events) > 0 { // carol a vu passer le partage avec tous
		<-evC.events
	}

	h.mustDo(sa, "PATCH", "/api/lists/"+l.ID, map[string]any{"members": []string{sb.User.ID}}, nil)
	if ev := evB.next(t); ev.Name != evList || !json.Valid([]byte(ev.Data)) {
		t.Fatalf("membre ajouté : %v", ev)
	}
	h.mustDo(sa, "PATCH", "/api/lists/"+l.ID, map[string]any{"members": []string{}}, nil)
	wantRemoved()
	evC.none(t)
}

// Réordonner : dans la même liste uniquement ; rejouer un déplacement ne change rien.
func TestMoveItem(t *testing.T) {
	h := newHarness(t)
	sa, sb := h.session(h.addUser("alice")), h.session(h.addUser("bob"))
	l := h.createList(sa, "Courses")
	a, _, c := h.createItem(sa, l.ID, "a"), h.createItem(sa, l.ID, "b"), h.createItem(sa, l.ID, "c")
	for _, step := range []struct{ id, before, want string }{{c.ID, a.ID, "cab"}, {c.ID, "", "abc"}, {c.ID, "", "abc"}} {
		h.expect(http.StatusOK, sa, "POST", "/api/items/"+step.id+"/move", map[string]any{"before": step.before})
		if o := h.order(sa); o != step.want {
			t.Fatalf("ordre : %s, attendu %s", o, step.want)
		}
	}
	// Cible dans une autre liste, inexistante, soi-même ou mal formée : refusé, rien ne bouge.
	x := h.createItem(sb, h.createList(sb, "B").ID, "x")
	for _, before := range []string{x.ID, newID(), a.ID, "pas-un-id"} {
		h.expect(http.StatusBadRequest, sa, "POST", "/api/items/"+a.ID+"/move", map[string]any{"before": before})
	}
	if o := h.order(sa); o != "abc" {
		t.Fatalf("ordre : %s", o)
	}
}

// Catégories : jamais cochées, déplacées avec leurs éléments, et seulement entre deux
// catégories (une catégorie n'en coupe jamais une autre en deux).
func TestCategories(t *testing.T) {
	h := newHarness(t)
	sa := h.session(h.addUser("alice"))
	l := h.createList(sa, "Courses")
	cat := func(text string) *Item {
		var it Item
		h.mustDo(sa, "POST", "/api/lists/"+l.ID+"/items", map[string]any{"nonce": newID(), "text": text, "category": true}, &it)
		if !it.Category {
			t.Fatalf("%s : pas une catégorie", text)
		}
		return &it
	}
	h.createItem(sa, l.ID, "a")
	f := cat("F")
	h.createItem(sa, l.ID, "b")
	h.createItem(sa, l.ID, "c")
	g := cat("G")
	d := h.createItem(sa, l.ID, "d")
	h.expect(http.StatusBadRequest, sa, "PATCH", "/api/items/"+f.ID, map[string]any{"checked": true})
	h.expect(http.StatusBadRequest, sa, "POST", "/api/items/"+f.ID+"/move", map[string]any{"before": d.ID})
	for _, step := range []struct{ id, before, want string }{
		{f.ID, "", "aGdFbc"},
		{f.ID, g.ID, "aFbcGd"},
		{d.ID, g.ID, "aFbcdG"}, // un élément, lui, passe d'une catégorie à l'autre
	} {
		h.expect(http.StatusOK, sa, "POST", "/api/items/"+step.id+"/move", map[string]any{"before": step.before})
		if o := h.order(sa); o != step.want {
			t.Fatalf("ordre : %s, attendu %s", o, step.want)
		}
	}
}

// « Supprimer les cochés » renvoyé tard (file hors ligne) : seuls les éléments vus cochés
// par le client partent, et seulement s'ils le sont encore.
func TestClearCheckedOnlySentIDs(t *testing.T) {
	h := newHarness(t)
	sa, sb := h.session(h.addUser("alice")), h.session(h.addUser("bob"))
	l := h.createList(sa, "Courses")
	h.mustDo(sa, "PATCH", "/api/lists/"+l.ID, map[string]any{"shared": true}, nil)
	seen, unchecked, later := h.createItem(sa, l.ID, "lait"), h.createItem(sa, l.ID, "pain"), h.createItem(sa, l.ID, "œufs")
	h.mustDo(sa, "PATCH", "/api/items/"+seen.ID, map[string]any{"checked": true}, nil)
	h.mustDo(sa, "PATCH", "/api/items/"+unchecked.ID, map[string]any{"checked": true}, nil)
	// Entre-temps, bob décoche « pain » et coche « œufs ».
	h.mustDo(sb, "PATCH", "/api/items/"+unchecked.ID, map[string]any{"checked": false}, nil)
	h.mustDo(sb, "PATCH", "/api/items/"+later.ID, map[string]any{"checked": true}, nil)

	h.mustDo(sa, "POST", "/api/lists/"+l.ID+"/clear-checked", map[string]any{"ids": []string{seen.ID, unchecked.ID}}, nil)
	if o := h.order(sa); o != "painœufs✓" {
		t.Fatalf("restants : %s", o)
	}
	ids := make([]string, maxClearIDs+1)
	for i := range ids {
		ids[i] = newID()
	}
	h.expect(http.StatusBadRequest, sa, "POST", "/api/lists/"+l.ID+"/clear-checked", map[string]any{"ids": ids})
}

// Annulation d'une suppression : l'élément revient à sa place, coché ou non, et un renvoi
// (file hors ligne) ne le recrée pas. Une liste supprimée revient avec son partage.
func TestRestoreItems(t *testing.T) {
	h := newHarness(t)
	sa := h.session(h.addUser("alice"))
	l := h.createList(sa, "Courses")
	a, b, c := h.createItem(sa, l.ID, "a"), h.createItem(sa, l.ID, "b"), h.createItem(sa, l.ID, "c")
	h.mustDo(sa, "PATCH", "/api/items/"+b.ID, map[string]any{"checked": true}, nil)
	restore := func(items ...map[string]any) []Item {
		var out struct{ Items []Item }
		h.mustDo(sa, "POST", "/api/lists/"+l.ID+"/restore", map[string]any{"items": items}, &out)
		return out.Items
	}
	h.expect(http.StatusNoContent, sa, "DELETE", "/api/items/"+b.ID, nil)
	again := map[string]any{"nonce": newID(), "text": "b", "checked": true, "position": b.Position}
	if got := restore(again); len(got) != 1 || got[0].Position != b.Position {
		t.Fatalf("restaurés : %+v", got)
	}
	if got := restore(again); len(got) != 0 {
		t.Fatalf("renvoi : %+v", got)
	}
	// Plusieurs suppressions restaurées une à une (du plus bas au plus haut) : chacune reprend sa place.
	h.expect(http.StatusNoContent, sa, "DELETE", "/api/items/"+a.ID, nil)
	h.expect(http.StatusNoContent, sa, "DELETE", "/api/items/"+c.ID, nil)
	restore(map[string]any{"nonce": newID(), "text": "c", "position": c.Position})
	restore(map[string]any{"nonce": newID(), "text": "a", "position": a.Position})
	if o := h.order(sa); o != "ab✓c" {
		t.Fatalf("ordre : %s", o)
	}
	h.expect(http.StatusBadRequest, sa, "POST", "/api/lists/"+l.ID+"/restore", map[string]any{"items": []map[string]any{{"nonce": newID(), "text": "F", "category": true, "checked": true}}})
	h.expect(http.StatusBadRequest, sa, "POST", "/api/lists/"+l.ID+"/restore", map[string]any{"items": []map[string]any{{"text": "sans nonce"}}})

	var back List
	h.mustDo(sa, "POST", "/api/lists", map[string]any{"nonce": newID(), "name": "Retour", "color": "rose", "shared": true, "position": 1}, &back)
	if !back.Shared || back.Position != 1 || back.Color != "rose" {
		t.Fatalf("liste restaurée : %+v", back)
	}
}
