package game

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

func containsControlOrEscape(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func lastEventFor(s *Server, fp string) string {
	ev := s.state.lastEvents[fp]
	if len(ev) == 0 {
		return ""
	}
	return ev[len(ev)-1]
}

func TestSanitizeText(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "the sky opens", "the sky opens"},
		{"whitespace", "  the\t\tsky\n\nopens  ", "the sky opens"},
		{"csi", "red \x1b[31mglow\x1b[0m now", "red glow now"},
		{"osc52_bel", "hi \x1b]52;c;c2VjcmV0\x07there", "hi there"},
		{"osc52_st", "hi \x1b]52;c;c2VjcmV0\x1b\\there", "hi there"},
		{"c0_c1_del", "a\x00b\x08c\x7fd\u0080e", "abcde"},
		{"invalid_utf8", "ok\xff\xfebye", "okbye"},
		{"c1_csi", "x \u009b31mred", "x red"},
		{"c1_osc", "a\u009d52;c;x\u009cb", "ab"},
		{"control_only", "\x1b[2J\x00\x07\t\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeText(tc.in)
			if got != tc.want {
				t.Fatalf("SanitizeText(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if !utf8.ValidString(got) || containsControlOrEscape(got) {
				t.Fatalf("SanitizeText left unsafe output: %q", got)
			}
		})
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := TruncateRunes("abcdef", 4); got != "abcd" {
		t.Fatalf("ascii truncate: %q", got)
	}
	// multi-byte UTF-8: cut on a rune boundary and keep valid UTF-8
	got := TruncateRunes("hé界🙂x", 3)
	if got != "hé界" || !utf8.ValidString(got) {
		t.Fatalf("multibyte truncate: %q (valid=%v)", got, utf8.ValidString(got))
	}
	if utf8.RuneCountInString(got) != 3 {
		t.Fatalf("multibyte rune count: %d", utf8.RuneCountInString(got))
	}
	if got := TruncateRunes("short", 10); got != "short" {
		t.Fatalf("no-op truncate changed text: %q", got)
	}
	if got := TruncateRunes("abc", 0); got != "" {
		t.Fatalf("zero max must return empty: %q", got)
	}
	if got := TruncateRunes("abc", -2); got != "" {
		t.Fatalf("negative max must return empty: %q", got)
	}
	got = TruncateRunes("a\xffb", 2)
	if got != "ab" || !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8 truncate: %q (valid=%v)", got, utf8.ValidString(got))
	}
}

func TestValidDisplayName(t *testing.T) {
	valid := []string{
		"Rosie", "Old Bren", "uX:harness-test-group", "Drover's Rest",
		strings.Repeat("a", displayNameMaxRunes),
	}
	for _, name := range valid {
		if !ValidDisplayName(name) {
			t.Errorf("ValidDisplayName(%q) = false, want true", name)
		}
	}
	invalid := []string{
		"", "   ", "a\tb", "a\nb",
		"wolves\x1b[31m", "hi\x1b]52;c;x\x07",
		"a\x00b", "a\x7fb", "a\u009bb",
		"bad\xffutf8", strings.Repeat("a", displayNameMaxRunes+1),
	}
	for _, name := range invalid {
		if ValidDisplayName(name) {
			t.Errorf("ValidDisplayName(%q) = true, want false", name)
		}
	}
	if got, err := sanitizeDisplayName("  Old   Bren  ", displayNameMaxRunes); err != nil || got != "Old Bren" {
		t.Fatalf("name normalization: %q, err=%v", got, err)
	}
	if _, err := sanitizeDisplayName("", displayNameMaxRunes); err == nil || err.Error() != "name required" {
		t.Fatalf("empty name error must stay 'name required': %v", err)
	}
}

func TestAnnounceSanitizeAndCap(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.Join("fp", "guest")

	raw := "hello\x1b]52;c;Zm9v\x07\x00 \x1b[31mworld\x7f"
	s.Announce(raw)
	got := lastEventFor(s, "fp")
	if got != "hello world" {
		t.Fatalf("Announce did not strip controls/OSC52: %q", got)
	}
	if containsControlOrEscape(got) {
		t.Fatalf("Announce leaked a control/escape: %q", got)
	}

	// 150 two-byte runes = 300 bytes: the shared cap trims on a rune
	// boundary to <=200 bytes and keeps valid UTF-8 (100 runes).
	long := strings.Repeat("é", 150)
	s.Announce(long)
	got = lastEventFor(s, "fp")
	if len(got) > announceMaxBytes {
		t.Fatalf("Announce exceeded byte cap: %d bytes", len(got))
	}
	if !utf8.ValidString(got) || containsControlOrEscape(got) {
		t.Fatalf("Announce truncation produced unsafe bytes: %q", got)
	}
	if utf8.RuneCountInString(got) != 100 {
		t.Fatalf("multibyte announce rune count = %d, want 100", utf8.RuneCountInString(got))
	}

	// GMAnnounce uses the same shared path/cap.
	if err := s.GMAnnounce(long); err != nil {
		t.Fatalf("GMAnnounce long multibyte: %v", err)
	}
	if gm := lastEventFor(s, "fp"); gm != got {
		t.Fatalf("GMAnnounce cap differs from Announce: %q vs %q", gm, got)
	}

	// ASCI oversize follows the same cap through both entry points.
	over := strings.Repeat("x", 250)
	s.Announce(over)
	httpGot := lastEventFor(s, "fp")
	if len(httpGot) != announceMaxBytes {
		t.Fatalf("Announce ASCII cap length = %d, want %d", len(httpGot), announceMaxBytes)
	}
	if err := s.GMAnnounce(over); err != nil {
		t.Fatalf("GMAnnounce oversize: %v", err)
	}
	if gm := lastEventFor(s, "fp"); gm != httpGot {
		t.Fatalf("GMAnnounce ASCII cap differs from Announce: %q vs %q", gm, httpGot)
	}

	// sanitized-empty announce is a no-op; GMAnnounce refuses it.
	before := lastEventFor(s, "fp")
	s.Announce(" \x1b[2J \x07 ")
	if lastEventFor(s, "fp") != before {
		t.Fatal("controls-only Announce must not emit an event")
	}
	if err := s.GMAnnounce(" \x1b[2J \x07 "); err == nil {
		t.Fatal("GMAnnounce must reject a controls-only announcement")
	}
}

func TestNameValidationOnSpawnAndPlace(t *testing.T) {
	s := newTestServer(t)
	flatten(s)

	badNames := []string{
		"bad\x1b[31mname", "bad\x1b]52;c;x\x07", "bad\x00name",
		"bad\x7fname", "bad\nname", "bad\xffname",
		strings.Repeat("n", displayNameMaxRunes+1),
	}
	for _, name := range badNames {
		if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{Name: name, Count: 1, Level: 1}); err == nil {
			t.Errorf("SpawnEnemyGroup accepted unsafe name %q", name)
		}
		if _, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectMerchant, Name: name}); err == nil {
			t.Errorf("PlaceObject accepted unsafe name %q", name)
		}
	}
	if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{Name: "   ", Count: 1, Level: 1}); err == nil {
		t.Fatal("whitespace-only enemy name must be rejected")
	}

	// valid names normalize whitespace and keep working
	e, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "  black   choir  ", Count: 1, Level: 1, X: intPtr(3), Y: intPtr(7),
	})
	if err != nil {
		t.Fatalf("normal valid spawn: %v", err)
	}
	if e.Name != "black choir" {
		t.Fatalf("spawn name not normalized: %q", e.Name)
	}
	obj, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectEnemyGroup, Name: "  held   choir  "})
	if err != nil {
		t.Fatalf("normal valid place: %v", err)
	}
	if obj.Name != "held choir" {
		t.Fatalf("object name not normalized: %q", obj.Name)
	}

	// edit rows allow an empty optional label but still reject controls
	if _, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectEdit, Name: "gate\x1b[31m",
		Tiles: json.RawMessage(`[{"x":2,"y":2,"g":"T"}]`),
	}); err == nil {
		t.Fatal("edit accepted an unsafe name")
	}
	if _, err := s.PlaceObject(ObjectSpec{
		Kind:  storage.ObjectEdit,
		Tiles: json.RawMessage(`[{"x":2,"y":2,"g":"T"}]`),
	}); err != nil {
		t.Fatalf("edit with optional empty name should work: %v", err)
	}

	// update_object name patches are validated too and failures don't mutate
	bad := "held\x1b[31mchoir"
	if _, err := s.UpdateObject(obj.ID, ObjectPatch{Name: &bad}); err == nil {
		t.Fatal("UpdateObject accepted unsafe name patch")
	}
	if got := s.Objects()[0].Name; got != "held choir" {
		t.Fatalf("failed name patch mutated row: %q", got)
	}
}

func TestNameValidationTerrainEditAndVillageData(t *testing.T) {
	s := newTestServer(t)
	flatten(s)

	// terrain edit labels and glyphs
	if _, err := s.TerrainEdit(TerrainEditSpec{
		Name: "road\x1b[31m", Tiles: []TileEdit{{X: 4, Y: 4, G: "T"}},
	}); err == nil {
		t.Fatal("TerrainEdit accepted an unsafe label")
	}
	for _, g := range []string{"\x1b", "\x00", "\n", "", "TT"} {
		if _, err := s.TerrainEdit(TerrainEditSpec{
			Name: "road", Tiles: []TileEdit{{X: 4, Y: 4, G: g}},
		}); err == nil {
			t.Errorf("TerrainEdit accepted unsafe glyph %q", g)
		}
	}
	if _, err := s.PlaceObject(ObjectSpec{
		Kind:  storage.ObjectEdit,
		Tiles: json.RawMessage(`[{"x":4,"y":4,"g":`),
	}); err == nil {
		t.Fatal("malformed edit tiles must be rejected")
	}

	// authored village payloads: valid passes, each unsafe/empty field fails
	valid := villagePayload(t, "Rosie", "hello there", "a task", "kill", "wolves",
		"ward", "keeps")
	if err := validateVillageData("ashfen", valid); err != nil {
		t.Fatalf("valid village data rejected: %v", err)
	}
	badCases := []struct {
		name    string
		payload json.RawMessage
	}{
		{"npc_name_esc", villagePayload(t, "Rosie\x1b]52;c;x\x07", "hello", "task", "kill", "wolves", "ward", "keeps")},
		{"npc_name_empty", villagePayload(t, "  ", "hello", "task", "kill", "wolves", "ward", "keeps")},
		{"convo_esc", villagePayload(t, "Rosie", "hi\x1b[31m there", "task", "kill", "wolves", "ward", "keeps")},
		{"convo_empty", villagePayload(t, "Rosie", "   ", "task", "kill", "wolves", "ward", "keeps")},
		{"convo_long", villagePayload(t, "Rosie", strings.Repeat("x", 201), "task", "kill", "wolves", "ward", "keeps")},
		{"quest_title_osc52", villagePayload(t, "Rosie", "hello", "bad\x1b]52;c;x\x07 title", "kill", "wolves", "ward", "keeps")},
		{"quest_title_empty", villagePayload(t, "Rosie", "hello", " ", "kill", "wolves", "ward", "keeps")},
		{"quest_objective_esc", villagePayload(t, "Rosie", "hello", "task", "ki\x1b[2Jll", "wolves", "ward", "keeps")},
		{"quest_target_control", villagePayload(t, "Rosie", "hello", "task", "kill", "wolves\x07", "ward", "keeps")},
		{"quest_target_empty", villagePayload(t, "Rosie", "hello", "task", "kill", "", "ward", "keeps")},
		{"item_name_esc", villagePayload(t, "Rosie", "hello", "task", "kill", "wolves", "ward\x1b[31m", "keeps")},
		{"item_desc_control", villagePayload(t, "Rosie", "hello", "task", "kill", "wolves", "ward", "keeps\x00")},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateVillageData("ashfen", tc.payload); err == nil {
				t.Fatalf("validateVillageData accepted %s", tc.name)
			}
		})
	}

	// and the same rejection rides PlaceObject's village path
	if _, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: "ashfen",
		Data: villagePayload(t, "Rosie", "hi\x1b[31m", "task", "kill", "wolves", "ward", "keeps"),
	}); err == nil {
		t.Fatal("PlaceObject accepted village with unsafe convo text")
	}
}

func villagePayload(t *testing.T, npcName, lineText, questTitle, objective, target, itemName, itemDesc string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"items": []map[string]any{{
			"id": "ashfen:ward", "name": itemName, "desc": itemDesc,
			"price": 5, "kind": "gear", "effect": "def:+1",
		}},
		"npcs": []map[string]any{{
			"type": "villager", "name": npcName, "x": 3, "y": 2,
			"convo": []map[string]any{{
				"text": lineText,
				"quest": map[string]any{
					"title": questTitle, "objective": objective, "target": target,
					"count": 1, "reward_coins": 1, "reward_xp": 1,
				},
			}},
		}},
	})
	if err != nil {
		t.Fatalf("marshal village payload: %v", err)
	}
	return raw
}

func TestSanitizeTalkAndQuest(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "sanitizeville", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.Join("fp", "guest")

	payload, err := json.Marshal(map[string]any{
		"npcs": []map[string]any{{
			"type": "villager", "name": "Ro\x1b]52;c;x\x07sie", "x": 3, "y": 2,
			"convo": []map[string]any{{
				"text": "hi \x1b[31mthere\x07",
				"quest": map[string]any{
					"title": "bad\x1b]52;c;x\x07 title", "objective": "kill",
					"target": "wol\x1b[2Jves", "count": 1, "reward_coins": 5, "reward_xp": 5,
				},
			}},
		}},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	row := storage.WorldObject{
		ID: 8, Kind: storage.ObjectVillage, Name: "clean\x1b[31mhold",
		HomeX: 50, HomeY: 20, Radius: 4, Payload: payload,
	}
	s.registerTown(row)
	s.enterTown(s.players["fp"], 8)
	tc := s.townOrBuild(8)
	if tc == nil {
		t.Fatal("town did not build")
	}
	if tc.Name != "cleanhold" || containsControlOrEscape(tc.Name) {
		t.Fatalf("town name not sanitized: %q", tc.Name)
	}
	if len(tc.Dots) != 1 || tc.Dots[0].Name != "Rosie" {
		t.Fatalf("npc name not sanitized: %+v", tc.Dots)
	}

	s.openTalk(s.players["fp"], tc, 0)
	talk := s.talks["fp"]
	if talk == nil || len(talk.Lines) != 1 {
		t.Fatalf("talk not open/sanitized: %+v", talk)
	}
	if talk.TownName != "cleanhold" || talk.Name != "Rosie" {
		t.Fatalf("talk identity not sanitized: %+v", talk)
	}
	if talk.Lines[0].Text != "hi there" {
		t.Fatalf("talk line not sanitized: %q", talk.Lines[0].Text)
	}
	if q := talk.Lines[0].Quest; q == nil || q.Title != "bad title" || q.Target != "wolves" {
		t.Fatalf("talk quest not sanitized: %+v", talk.Lines[0].Quest)
	}
	if containsControlOrEscape(lastEventFor(s, "fp")) {
		t.Fatalf("openTalk event leaked controls: %q", lastEventFor(s, "fp"))
	}

	s.advanceTalk(s.players["fp"])
	p := s.players["fp"]
	if len(p.quests) != 1 {
		t.Fatalf("quest not granted: %+v", p.quests)
	}
	q := p.quests[0]
	if q.Title != "bad title" || q.Target != "wolves" || containsControlOrEscape(q.Title+q.Target) {
		t.Fatalf("granted quest not sanitized: %+v", q)
	}
	if containsControlOrEscape(lastEventFor(s, "fp")) {
		t.Fatalf("quest event leaked controls: %q", lastEventFor(s, "fp"))
	}

	// direct grant path sanitizes too (narrated/legacy quest specs)
	s.grantQuest(p, &QuestSpec{
		Title: "direct\x1b]52;c;x\x07 title", Objective: "ki\x1b[31mll",
		Target: "wolves\x1b[2J", Count: 1,
	})
	last := p.quests[len(p.quests)-1]
	if last.Title != "direct title" || last.Objective != "kill" || last.Target != "wolves" {
		t.Fatalf("grantQuest did not sanitize: %+v", last)
	}
	if containsControlOrEscape(lastEventFor(s, "fp")) {
		t.Fatalf("direct quest event leaked controls: %q", lastEventFor(s, "fp"))
	}
}

func TestGMVillageNameValidation(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "gmnames", Seed: 20260909, WW: WorldW, WH: WorldH})
	if err := s.GMRaiseVillage("  "); err == nil {
		t.Fatal("empty village name must be refused")
	}
	for _, name := range []string{
		"bad\x1b]52;c;x\x07name", "bad\x00name", "bad\nname",
		strings.Repeat("v", displayNameMaxRunes+1),
	} {
		if err := s.GMRaiseVillage(name); err == nil {
			t.Errorf("GMRaiseVillage accepted unsafe name %q", name)
		}
	}
	if err := s.GMRaiseVillage("  Drover's   Rest  "); err != nil {
		t.Fatalf("valid village raise failed: %v", err)
	}
	found := false
	for _, card := range s.Towns() {
		if card.Name == "Drover's Rest" {
			found = true
		}
	}
	if !found {
		t.Fatalf("raised village missing or name not normalized: %+v", s.Towns())
	}
}
