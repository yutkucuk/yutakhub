package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// Editing one item's texts must change those texts and nothing else in catalog.json:
// not the order of the fields, not the fields this app does not know about.
func TestEditCatalogTexts(t *testing.T) {
	raw, err := os.ReadFile("../catalog.json")
	if err != nil {
		t.Skip("no catalog.json next to the app folder")
	}
	var before Catalog
	if err := json.Unmarshal(raw, &before); err != nil {
		t.Fatal(err)
	}
	for _, g := range before.Games {
		// the same texts written back: the file must come out byte for byte the same
		same := PubTexts{Name: g.Name, Category: g.category(), SummaryTr: g.Mod.Summary["tr"], SummaryEn: g.Mod.Summary["en"],
			NotesTr: g.Mod.Notes["tr"], NotesEn: g.Mod.Notes["en"]}
		out, err := editCatalogTexts(raw, g.ID, same)
		if err != nil {
			t.Fatalf("%s: %v", g.ID, err)
		}
		var a, b any
		json.Unmarshal(raw, &a)
		json.Unmarshal(out, &b)
		// an item without a category gets the one it is already shown under written out; nothing else may differ
		for _, x := range a.(map[string]any)["games"].([]any) {
			if m := x.(map[string]any); m["id"] == g.ID && m["category"] == nil {
				m["category"] = g.category()
			}
		}
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if !bytes.Equal(ja, jb) {
			t.Errorf("%s: writing the same texts back changed the catalog", g.ID)
		}
		// new texts: only they change
		edit := same
		edit.Name, edit.SummaryTr, edit.NotesEn, edit.Category = "Yeni <Ad> & Co", "özet ğüşiöç", "line one\nline two", "app"
		out, err = editCatalogTexts(raw, g.ID, edit)
		if err != nil {
			t.Fatalf("%s: %v", g.ID, err)
		}
		var after Catalog
		if err := json.Unmarshal(out, &after); err != nil {
			t.Fatalf("%s: result is not a catalog: %v", g.ID, err)
		}
		for i, x := range after.Games {
			if x.ID != g.ID {
				continue
			}
			if x.Name != edit.Name || x.Category != "app" || x.Mod.Summary["tr"] != edit.SummaryTr || x.Mod.Notes["en"] != edit.NotesEn {
				t.Errorf("%s: the edit did not arrive: %+v", g.ID, x.Mod.Summary)
			}
			if x.Mod.SHA256 != before.Games[i].Mod.SHA256 || x.Mod.URL != before.Games[i].Mod.URL {
				t.Errorf("%s: the package fields changed", g.ID)
			}
		}
		if !bytes.Contains(out, []byte("Yeni <Ad> & Co")) {
			t.Errorf("%s: < > & were escaped", g.ID)
		}
		if strings.Contains(string(raw), `"pck"`) && !strings.Contains(string(out), `"pck"`) {
			t.Errorf("%s: a field the app does not know (pck) was dropped", g.ID)
		}
	}
	if _, err := editCatalogTexts(raw, "no-such-item", PubTexts{Name: "x", Category: "app"}); err == nil {
		t.Error("an unknown item must be an error")
	}
}
