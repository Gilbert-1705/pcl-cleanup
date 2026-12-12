package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
)

// Regression tests for the findings of the audit of 26.11.2026 (SEC-0002 to
// SEC-0005 and SEC-0011 to SEC-0013).

func overviewFor(t *testing.T, h http.Handler, person string) State {
	t.Helper()

	rec := call(t, h, person, "GET", "/overview", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("overview for %s: %d %s", person, rec.Code, rec.Body)
	}

	var state State
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}

	return state
}

// printerHistory is autoPrinter after one dry run, which writes the files it
// would delete into the history, and with a reason why the rule was skipped.
func printerHistory(t *testing.T) (*module, http.Handler, *fakeAccess) {
	t.Helper()

	m, _, access := autoPrinter(t, nil)

	runs := m.runAll(context.Background(), bySchedule)
	if len(runs) != 1 || len(runs[0].Deleted) == 0 || runs[0].Device != "dev-1" {
		t.Fatalf("the dry run wrote %+v", runs)
	}

	m.mu.Lock()
	m.skipped = map[string]string{"usb": "the printer Core One is printing"}
	m.mu.Unlock()

	return m, m.routes(), access
}

// SEC-0002: a person who may open the extension but not observe the printer
// learns nothing about it.
func TestTheOverviewShowsAPrinterOnlyToWhoMayObserveIt(t *testing.T) {
	_, h, access := printerHistory(t)

	anna := overviewFor(t, h, "user:anna")
	if !hasPrinterDetails(anna) {
		t.Fatalf("anna, who may observe and operate dev-1, does not see it: %+v", anna)
	}

	for _, name := range []string{"user:gast", ""} {
		state := overviewFor(t, h, name)
		assertNothingAboutThePrinter(t, name, state)
	}

	// When the server cannot answer, nothing is shown either.
	access.mu.Lock()
	access.fail = errors.New("unreachable")
	access.mu.Unlock()

	assertNothingAboutThePrinter(t, "anna while the server is unreachable", overviewFor(t, h, "user:anna"))
}

func hasPrinterDetails(state State) bool {
	var rule, files, author, skipped bool

	for _, r := range state.Rules {
		if r.ID == "usb" && r.Device == "dev-1" && !r.Hidden {
			rule = true
			author = r.SavedBy == "user:anna"
		}
	}

	for _, run := range state.History {
		files = files || (len(run.Deleted) > 0 && run.Device == "dev-1")
	}

	_, skipped = state.Skipped["usb"]

	return rule && files && author && skipped && len(state.AllowedDevices) == 1
}

func assertNothingAboutThePrinter(t *testing.T, who string, state State) {
	t.Helper()

	raw, _ := json.Marshal(state)
	for _, secret := range []string{"dev-1", "teil-", "Core One", "user:anna", `"usb"` + `,"path"`} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("%s sees %q: %s", who, secret, raw)
		}
	}

	for _, r := range state.Rules {
		if r.ID == "usb" && (!r.Hidden || r.Device != "" || r.Path != "" || r.CopyStorage != "" || r.Pattern != "") {
			t.Errorf("%s sees the printer rule %+v", who, r)
		}

		if r.SavedBy != "" {
			t.Errorf("%s sees who saved %s: %s", who, r.ID, r.SavedBy)
		}
	}

	for _, run := range state.History {
		if len(run.Deleted) > 0 || run.Device != "" {
			t.Errorf("%s sees the files of a printer run: %+v", who, run)
		}
	}

	if len(state.Skipped) > 0 || len(state.AllowedDevices) > 0 {
		t.Errorf("%s sees skipped %v and devices %v", who, state.Skipped, state.AllowedDevices)
	}
}

// SEC-0002: asking for the plan of a printer rule tells nothing either.
func TestThePlanOfAHiddenPrinterRuleSaysNothing(t *testing.T) {
	_, h, _ := printerHistory(t)

	rec := call(t, h, "user:gast", "GET", "/plan?rule=usb", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "dev-1") || !strings.Contains(rec.Body.String(), errHiddenText) {
		t.Fatalf("gast got %d %s", rec.Code, rec.Body)
	}
}

// SEC-0002: a run written before 0.5.0 names files but no printer, so its
// files are shown to nobody.
func TestAnOldRunWithFilesButNoPrinterShowsNoFiles(t *testing.T) {
	m, h, _ := printerHistory(t)
	m.history.add(RunRecord{At: now, By: "automatisch", Rule: "USB", Deleted: []string{"alt.bgcode"}})

	for _, run := range overviewFor(t, h, "user:anna").History {
		if len(run.Deleted) > 0 && run.Device == "" {
			t.Fatalf("anna sees the files of an old run: %+v", run)
		}
	}
}

// SEC-0002: a person who may change only the storage rules saves the list
// they were shown, with the printer rule hidden, and the printer rule stays
// as it was.
func TestAHiddenRuleSurvivesASaveByWhoCannotSeeIt(t *testing.T) {
	m, h, access := printerHistory(t)
	access.mu.Lock()
	access.allow["user:gast write_storage resource_kind/storage"] = true
	access.mu.Unlock()

	shown := overviewFor(t, h, "user:gast").Rules

	for i := range shown {
		if shown[i].ID == "usb" && !shown[i].Hidden {
			t.Fatalf("the printer rule is not hidden: %+v", shown[i])
		}

		if !shown[i].Hidden {
			shown[i].KeepDays = 99
		}
	}

	body, _ := json.Marshal(shown)
	if rec := call(t, h, "user:gast", "PUT", "/rules", string(body)); rec.Code != http.StatusOK {
		t.Fatalf("gast could not save: %d %s", rec.Code, rec.Body)
	}

	stored, err := m.rules.load()
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range stored {
		if r.ID == "usb" && (r.Device != "dev-1" || r.SavedBy != "user:anna" || !r.Enabled || r.Hidden) {
			t.Fatalf("the printer rule changed: %+v", r)
		}
	}
}

// SEC-0005: removing a rule takes the right to delete where it points.
func TestRemovingARuleNeedsTheRightToDeleteThere(t *testing.T) {
	m, h, access := printerHistory(t)

	if rec := call(t, h, "user:gast", "PUT", "/rules", "[]"); rec.Code != http.StatusForbidden {
		t.Fatalf("gast removed every rule: %d %s", rec.Code, rec.Body)
	}

	// May delete in the storages, but not on the printer: still no.
	access.mu.Lock()
	access.allow["user:gast write_storage resource_kind/storage"] = true
	access.mu.Unlock()

	if rec := call(t, h, "user:gast", "PUT", "/rules", "[]"); rec.Code != http.StatusForbidden {
		t.Fatalf("gast removed the printer rule: %d %s", rec.Code, rec.Body)
	}

	if rules, _ := m.rules.load(); len(rules) == 0 {
		t.Fatal("the rules are gone")
	}

	if rec := call(t, h, "user:anna", "PUT", "/rules", "[]"); rec.Code != http.StatusOK {
		t.Fatalf("anna could not remove her rules: %d %s", rec.Code, rec.Body)
	}
}

// SEC-0005: a save names the list it was made on; a save made on an older
// list, or on none, is refused.
func TestASaveOnAnOldListIsRefused(t *testing.T) {
	_, h, _ := printerHistory(t)

	version := versionFor(t, h, "user:anna")
	rules := overviewFor(t, h, "user:anna").Rules
	body, _ := json.Marshal(rules)

	put := func(match string) int {
		headers := map[string][]string{"Content-Type": {"application/json"}}
		if match != "" {
			headers["If-Match"] = []string{match}
		}

		return send(t, h, routesapi.Request{
			Method: "PUT", Path: "/rules", Body: body, Principal: "user:anna", Headers: headers,
		}).Code
	}

	if code := put(""); code != http.StatusPreconditionRequired {
		t.Fatalf("a save without If-Match: %d", code)
	}

	// Two people read the same list. The first one changes a rule.
	first := append([]Rule{}, rules...)
	first[0].KeepDays++
	body, _ = json.Marshal(first)

	if code := put(`"` + version + `"`); code != http.StatusOK {
		t.Fatalf("the first save: %d", code)
	}

	// The second one saves what they read, which would undo the change.
	body, _ = json.Marshal(rules)

	if code := put(`"` + version + `"`); code != http.StatusPreconditionFailed {
		t.Fatalf("a second save on the same old list: %d", code)
	}

	if code := put(`W/"` + versionFor(t, h, "user:anna") + `"`); code != http.StatusOK {
		t.Fatalf("a save on the current list: %d", code)
	}
}

// SEC-0011: a folder rule takes no pattern; one saved before 0.5.0 still loads.
func TestAFolderRuleTakesNoPattern(t *testing.T) {
	m, h := newModule(t, Settings{AutoInterval: "0s", AllowedStorages: []string{"local"}}, &fakeAccess{allow: map[string]bool{
		"user:anna write_storage resource_kind/storage": true,
	}})

	// The same rules without the pattern are saved: only the pattern is refused.
	clean, _ := json.Marshal(defaultRules())
	if rec := call(t, h, "user:anna", "PUT", "/rules", string(clean)); rec.Code != http.StatusOK {
		t.Fatalf("the default rules: %d %s", rec.Code, rec.Body)
	}

	rules := defaultRules()
	for i := range rules {
		if rules[i].Mode == modeFolders {
			rules[i].Pattern = "*.mp4"
		}
	}

	body, _ := json.Marshal(rules)
	if rec := call(t, h, "user:anna", "PUT", "/rules", string(body)); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a folder rule with a pattern: %d %s", rec.Code, rec.Body)
	}

	raw, _ := json.Marshal(rules)
	if err := os.WriteFile(m.rules.path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, err := m.rules.load()
	if err != nil {
		t.Fatalf("an old folder rule with a pattern does not load: %v", err)
	}

	for _, r := range loaded {
		if r.Mode == modeFolders && r.Pattern != "" {
			t.Fatalf("the pattern stayed: %+v", r)
		}
	}
}

// SEC-0004: what gets deleted is the path the printer reports, so the path
// itself has to be a print file directly in the rule's folder.
func TestOnlyAPrintFileDirectlyInTheFolderIsOffered(t *testing.T) {
	cases := map[string]bool{
		"usb/teil.bgcode":       true,
		"usb/TEIL~1.BGC":        true,
		"USB/Halter.GCODE":      true,
		"usb/HALTER~1.GCO":      true,
		"usb/sub/teil.bgcode":   false,
		"usb/settings.ini":      false,
		"usb/firmware.bbf":      false,
		"other/teil.bgcode":     false,
		"usb/../usb/x.bgcode":   false,
		"usb/teil.bgcode.ini":   false,
		"":                      false,
		"usb\\teil.bgcode":      false,
		"usb/teil.bgcode/x.gco": false,
	}

	for p, want := range cases {
		if got := printPathIn(p, "usb"); got != want {
			t.Errorf("%q: %v, want %v", p, got, want)
		}
	}

	printers := &fakePrinters{device: deviceapi.Device{ID: "dev-1", Name: "Core One", Connected: true}}
	printers.files = []deviceapi.File{
		{Path: "usb/sub/settings.ini", Name: "SETTIN~1.INI", DisplayName: "harmlos.bgcode", Size: 1, Modified: daysAgo(400).Unix()},
		{Path: "usb/echt.bgcode", Name: "echt.bgcode", Size: 1, Modified: daysAgo(400).Unix()},
	}

	rule := printerRule()
	rule.KeepNewest, rule.SkipCopyCheck, rule.CopyStorage, rule.CopyPath = 0, true, "", ""

	plan := planPrinter(context.Background(), printers, &fakeCopies{sizes: map[string]int64{}}, rule, "user:anna", now)
	if plan.Error != "" || len(plan.Delete) != 1 || plan.Delete[0] != "usb/echt.bgcode" {
		t.Fatalf("plan %+v", plan)
	}
}

// SEC-0003: a copy that appeared well after the file on the printer is not
// taken as its copy.
func TestACopyMuchNewerThanThePrintFileDoesNotCount(t *testing.T) {
	printed := daysAgo(100)

	cases := []struct {
		name   string
		copied time.Time
		want   bool
	}{
		{"uploaded before the print file", printed.Add(-time.Hour), true},
		{"a few hours later, as a time zone shifts it", printed.Add(5 * time.Hour), true},
		{"two days later", printed.Add(48 * time.Hour), false},
		{"no time", time.Time{}, false},
	}

	for _, c := range cases {
		if got := copyFits(c.copied, printed); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}

	if copyFits(printed, time.Time{}) {
		t.Error("a print file without a time fits a copy")
	}

	// The same through a plan: one copy too new, one fine.
	printers := &fakePrinters{device: deviceapi.Device{ID: "dev-1", Name: "Core One", Connected: true}}
	printers.files = []deviceapi.File{
		{Path: "usb/a.bgcode", Name: "a.bgcode", Size: 10, Modified: printed.Unix()},
		{Path: "usb/b.bgcode", Name: "b.bgcode", Size: 10, Modified: printed.Unix()},
	}

	copies := &fakeCopies{
		sizes:  map[string]int64{"drucke/a.bgcode": 10, "drucke/b.bgcode": 10},
		mtimes: map[string]int64{"drucke/a.bgcode": now.Unix()},
	}

	rule := printerRule()
	rule.KeepNewest = 0

	plan := planPrinter(context.Background(), printers, copies, rule, "user:anna", now)
	if plan.Error != "" || len(plan.Delete) != 1 || plan.Delete[0] != "usb/b.bgcode" || plan.KeptNoCopy != 1 {
		t.Fatalf("plan %+v", plan)
	}
}

// SEC-0012: the routes that change something take JSON only, which a page of
// another site cannot send without the browser asking first.
func TestChangingRoutesTakeJSONOnly(t *testing.T) {
	_, h, _ := printerHistory(t)

	for _, route := range []struct{ method, path, body string }{
		{"POST", "/runs", `{"rule":"Camera snapshots","units":1}`},
		{"POST", "/auto/run", `{}`},
		{"PUT", "/rules", `[]`},
	} {
		for _, kind := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x"} {
			headers := map[string][]string{"If-Match": {versionFor(t, h, "user:anna")}}
			if kind != "" {
				headers["Content-Type"] = []string{kind}
			}

			rec := send(t, h, routesapi.Request{
				Method: route.method, Path: route.path, Body: []byte(route.body), Principal: "user:anna", Headers: headers,
			})
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Errorf("%s %s as %q: %d", route.method, route.path, kind, rec.Code)
			}
		}
	}
}

// SEC-0013: the history is written through a file of its own and a rename.
func TestTheHistoryIsWrittenWhole(t *testing.T) {
	dir := t.TempDir()
	h := loadHistory(filepath.Join(dir, "verlauf.json"))

	for i := range 3 {
		h.add(RunRecord{At: now, By: bySchedule, Rule: "r", Units: i})
	}

	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "verlauf.json" {
		t.Fatalf("files left: %v", entries)
	}

	if again := loadHistory(filepath.Join(dir, "verlauf.json")); len(again.list()) != 3 {
		t.Fatalf("history read back: %+v", again.list())
	}
}

// R-01 (re-check of 27.11.2026): who cleaned up by hand comes only to that
// person and to a person who may change the rule, as saved_by does.
func TestWhoCleanedUpByHandShowsOnlyToWhoMayChangeTheRule(t *testing.T) {
	access := &fakeAccess{allow: map[string]bool{"user:anna write_storage resource_kind/storage": true}}
	_, h := newModule(t, checked(t, Settings{AutoInterval: "0s", AllowedStorages: []string{"local"}}), access)

	body := `{"rule":"Camera snapshots","units":1,"files":1,"freed":1}`
	if rec := call(t, h, "user:anna", "POST", "/runs", body); rec.Code != http.StatusCreated {
		t.Fatalf("anna could not record her cleanup: %d %s", rec.Code, rec.Body)
	}

	byOf := func(person string) string {
		t.Helper()

		history := overviewFor(t, h, person).History
		if len(history) != 1 {
			t.Fatalf("%s sees %d runs", person, len(history))
		}

		return history[0].By
	}

	if by := byOf("user:anna"); by != "hand:user:anna" {
		t.Errorf("anna reads her own run as %q", by)
	}

	for _, person := range []string{"user:gast", ""} {
		if by := byOf(person); by != byHandHidden {
			t.Errorf("%q reads who cleaned up: %q", person, by)
		}
	}

	// May delete there, so may see who did.
	access.mu.Lock()
	access.allow["user:bob write_storage resource_kind/storage"] = true
	access.mu.Unlock()

	if by := byOf("user:bob"); by != "hand:user:anna" {
		t.Errorf("bob, who may change the rule, reads %q", by)
	}

	// A run whose rule is gone names nobody to others.
	if rec := call(t, h, "user:anna", "PUT", "/rules", "[]"); rec.Code != http.StatusOK {
		t.Fatalf("anna could not remove the rules: %d %s", rec.Code, rec.Body)
	}

	if by := byOf("user:bob"); by != byHandHidden {
		t.Errorf("bob reads who ran a rule that is gone: %q", by)
	}
}

// R-02 (re-check of 27.11.2026): rules_version is keyed, so it cannot be
// checked against a guess of the rules, hidden ones included.
func TestTheRulesVersionCannotBeCheckedAgainstAGuess(t *testing.T) {
	rules := []Rule{printerRule()}

	raw, _ := json.Marshal(rules)
	plain := sha256.Sum256(raw)

	version := rulesVersion(rules)
	if version == hex.EncodeToString(plain[:8]) {
		t.Fatal("the version is the plain hash of the rules")
	}

	if len(version) != 16 || version != rulesVersion(rules) {
		t.Fatalf("the version is not 16 stable hex digits: %q", version)
	}

	other := printerRule()
	other.KeepDays++
	if rulesVersion([]Rule{other}) == version {
		t.Fatal("a changed rule keeps its version")
	}
}

// R-04 (re-check of 27.11.2026): a rule of the same name put first must not
// tell who ran another rule by hand. Names are unique, and two stored rules
// of one name, kept from before, name nobody.
func TestARuleOfTheSameNameDoesNotTellWhoRanAnother(t *testing.T) {
	access := &fakeAccess{allow: map[string]bool{
		"user:anna write_storage resource_kind/storage": true,
		"user:anna operate device/dev-1":                true,
		"user:anna observe device/dev-1":                true,
		"user:bob write_storage resource_kind/storage":  true,
	}}
	m, h := newModule(t, checked(t, Settings{AutoInterval: "0s", AllowedStorages: []string{"local"}, AllowedDevices: []string{"dev-1"}}), access)

	rule := printerRule()
	rule.Name = "Old print files"

	body, _ := json.Marshal(append(defaultRules(), rule))
	if rec := call(t, h, "user:anna", "PUT", "/rules", string(body)); rec.Code != http.StatusOK {
		t.Fatalf("anna could not add her printer rule: %d %s", rec.Code, rec.Body)
	}

	if rec := call(t, h, "user:anna", "POST", "/runs", `{"rule":"Old print files","units":1,"files":1,"freed":1}`); rec.Code != http.StatusCreated {
		t.Fatalf("anna could not record her cleanup: %d %s", rec.Code, rec.Body)
	}

	// bob may change storage rules, not the printer rule.
	if by := overviewFor(t, h, "user:bob").History[0].By; by != byHandHidden {
		t.Fatalf("bob reads who ran anna's printer rule: %q", by)
	}

	// The attack: bob's own storage rule of the same name, put first.
	twin := defaultRules()[0]
	twin.ID, twin.Name = "twin", "old print files"

	stored, _ := m.rules.load()
	shown := overviewFor(t, h, "user:bob").Rules

	body, _ = json.Marshal(append([]Rule{twin}, shown...))
	if rec := call(t, h, "user:bob", "PUT", "/rules", string(body)); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a second rule of the same name was saved: %d %s", rec.Code, rec.Body)
	}

	if by := overviewFor(t, h, "user:bob").History[0].By; by != byHandHidden {
		t.Fatalf("bob reads who ran anna's printer rule: %q", by)
	}

	// Two rules of one name already stored: the run names nobody to bob.
	if err := m.rules.save(append([]Rule{{
		ID: "twin", Name: "Old print files", Enabled: false, Target: "storage", Storage: "local",
		Path: "camera", Mode: "files", Pattern: "*.jpg", KeepDays: 14,
	}}, stored...)); err != nil {
		t.Fatal(err)
	}

	if by := overviewFor(t, h, "user:bob").History[0].By; by != byHandHidden {
		t.Fatalf("with two stored rules of one name, bob reads %q", by)
	}

	if by := overviewFor(t, h, "user:anna").History[0].By; by != "hand:user:anna" {
		t.Fatalf("anna does not see her own run: %q", by)
	}
}

// Marketplace review of 0.5.0, point 1: POST /runs records a run only for a
// person who may delete where the rule points.
func TestOnlyWhoMayDeleteThereRecordsARun(t *testing.T) {
	access := &fakeAccess{allow: map[string]bool{"user:anna write_storage resource_kind/storage": true}}
	_, h := newModule(t, checked(t, Settings{AutoInterval: "0s", AllowedStorages: []string{"local"}}), access)

	body := `{"rule":"Camera snapshots","units":1,"files":1,"freed":1}`

	for _, person := range []string{"user:gast", ""} {
		if rec := call(t, h, person, "POST", "/runs", body); rec.Code != http.StatusForbidden {
			t.Errorf("%q recorded a run: %d %s", person, rec.Code, rec.Body)
		}
	}

	if history := overviewFor(t, h, "user:anna").History; len(history) != 0 {
		t.Fatalf("refused runs are in the history: %+v", history)
	}

	if rec := call(t, h, "user:anna", "POST", "/runs", body); rec.Code != http.StatusCreated {
		t.Fatalf("anna could not record her run: %d %s", rec.Code, rec.Body)
	}
}

// Marketplace review of 0.5.0, point 2: POST /auto/run runs only the rules
// whose printer the caller may operate, and answers what the caller may see.
func TestTheRunOnRequestOnlyRunsTheCallersPrinters(t *testing.T) {
	m, printers, access := autoPrinter(t, func(s *Settings) { s.AutoInterval = "1h"; s.PrinterAutoDryRun = ptr(false) })
	h := m.routes()

	rec := call(t, h, "user:gast", "POST", "/auto/run", "{}")
	if rec.Code != http.StatusOK || len(printers.deleted) != 0 || strings.Contains(rec.Body.String(), "bgcode") {
		t.Fatalf("gast ran anna's printer rule: %d %s, deleted %v", rec.Code, rec.Body, printers.deleted)
	}

	if rec = call(t, h, "", "POST", "/auto/run", "{}"); rec.Code != http.StatusForbidden || len(printers.deleted) != 0 {
		t.Fatalf("nobody ran the printer rule: %d %s", rec.Code, rec.Body)
	}

	// bob may operate the printer but not observe it: the rule runs, the
	// answer names no files.
	access.mu.Lock()
	access.allow["user:bob operate device/dev-1"] = true
	access.mu.Unlock()

	rec = call(t, h, "user:bob", "POST", "/auto/run", "{}")

	var answer struct {
		Runs []RunRecord `json:"runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("bob: %d %s", rec.Code, rec.Body)
	}

	if len(answer.Runs) != 1 || len(answer.Runs[0].Deleted) != 0 || answer.Runs[0].Device != "" {
		t.Fatalf("bob's answer: %+v", answer.Runs)
	}

	if len(printers.deleted) == 0 {
		t.Fatal("bob's request ran nothing")
	}

	// anna may also observe it and sees the files.
	if runs := overviewFor(t, h, "user:anna").History; len(runs) == 0 || len(runs[0].Deleted) == 0 {
		t.Fatalf("anna does not see the run's files: %+v", runs)
	}
}

// Marketplace review of 0.5.0, point 3: changing a rule needs the right where
// it points now and where it pointed before.
func TestChangingARuleNeedsTheRightWhereItPointedBefore(t *testing.T) {
	access := &fakeAccess{allow: map[string]bool{
		"user:anna write_storage resource_kind/storage": true,
		"user:anna operate device/dev-1":                true,
		"user:anna observe device/dev-1":                true,
		"user:bob write_storage resource_kind/storage":  true,
		"user:bob observe device/dev-1":                 true,
	}}
	_, h := newModule(t, checked(t, Settings{AutoInterval: "0s", AllowedStorages: []string{"local"}, AllowedDevices: []string{"dev-1"}}), access)

	rule := printerRule()
	body, _ := json.Marshal(append(defaultRules(), rule))
	if rec := call(t, h, "user:anna", "PUT", "/rules", string(body)); rec.Code != http.StatusOK {
		t.Fatalf("anna could not save her printer rule: %d %s", rec.Code, rec.Body)
	}

	// bob turns anna's printer rule into a storage rule he may change.
	moved := Rule{
		ID: rule.ID, Name: rule.Name, Enabled: false, Target: "storage", Storage: "local",
		Path: "camera", Mode: "files", Pattern: "*.jpg", KeepDays: 14,
	}
	body, _ = json.Marshal(append(defaultRules(), moved))

	if rec := call(t, h, "user:bob", "PUT", "/rules", string(body)); rec.Code != http.StatusForbidden {
		t.Fatalf("bob moved anna's printer rule: %d %s", rec.Code, rec.Body)
	}

	for _, kept := range overviewFor(t, h, "user:anna").Rules {
		if kept.ID == rule.ID && !kept.printer() {
			t.Fatalf("the printer rule changed: %+v", kept)
		}
	}

	// anna may, she may delete in both places.
	if rec := call(t, h, "user:anna", "PUT", "/rules", string(body)); rec.Code != http.StatusOK {
		t.Fatalf("anna could not move her own rule: %d %s", rec.Code, rec.Body)
	}
}

func TestTheErrorOfARunByHandOnAPrinterShowsOnlyToWhoMaySeeThePrinter(t *testing.T) {
	m, h, _ := printerHistory(t)

	failed := "Core One: usb/teil-1.bgcode is in use"

	body, _ := json.Marshal(RunRecord{Rule: "USB", Error: failed})
	rec := call(t, h, "user:anna", "POST", "/runs", string(body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("anna could not record her run: %d %s", rec.Code, rec.Body)
	}

	var recorded RunRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &recorded); err != nil || recorded.Device != "dev-1" {
		t.Fatalf("the run by hand names printer %q (%v)", recorded.Device, err)
	}

	// A run by hand written before 0.5.2 names no printer.
	m.history.add(RunRecord{At: now, By: byHand + "user:anna", Rule: "USB", Error: failed})

	errorsOf := func(person string) []string {
		t.Helper()

		var texts []string
		for _, run := range overviewFor(t, h, person).History {
			if run.By != bySchedule {
				texts = append(texts, run.Error)
			}
		}

		return texts
	}

	if got := errorsOf("user:anna"); len(got) != 2 || got[0] != failed || got[1] != failed {
		t.Errorf("anna, who may see the printer, reads %q", got)
	}

	for _, person := range []string{"user:gast", ""} {
		assertNothingAboutThePrinter(t, person, overviewFor(t, h, person))

		if got := errorsOf(person); len(got) != 2 || got[0] != errHiddenText || got[1] != errHiddenText {
			t.Errorf("%q reads %q", person, got)
		}
	}
}
