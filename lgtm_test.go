package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
	"github.com/muesli/termenv"
)

const sampleDiff = `diff --git a/src/a.go b/src/a.go
index 111..222 100644
--- a/src/a.go
+++ b/src/a.go
@@ -1,3 +1,4 @@
 package a
-var x = 1
+var x = 2
+var y = 3
@@ -10,2 +11,2 @@ func f() {
-	return
+	return nil
diff --git a/old.txt b/old.txt
deleted file mode 100644
index 333..000
--- a/old.txt
+++ /dev/null
@@ -1 +0,0 @@
-bye
diff --git a/img.png b/img.png
new file mode 100644
Binary files /dev/null and b/img.png differ
`

func TestParseDiff(t *testing.T) {
	files := parseDiff(sampleDiff)
	if len(files) != 3 {
		t.Fatalf("want 3 files, got %d", len(files))
	}

	a := files[0]
	if a.Path != "src/a.go" || a.Add != 3 || a.Del != 2 {
		t.Errorf("a.go: got path=%q +%d -%d", a.Path, a.Add, a.Del)
	}
	body := a.Body()
	if body[0] != "@@ -1,3 +1,4 @@" {
		t.Errorf("body should start at first hunk, got %q", body[0])
	}
	if len(a.hunkStarts) != 2 || a.hunkStarts[0] != 0 || body[a.hunkStarts[1]][:2] != "@@" {
		t.Errorf("unexpected hunk starts %v", a.hunkStarts)
	}

	if files[1].Path != "old.txt" || files[1].Del != 1 {
		t.Errorf("deleted file: got path=%q -%d", files[1].Path, files[1].Del)
	}

	bin := files[2]
	if bin.Path != "img.png" || len(bin.Body()) != len(bin.Lines) {
		t.Errorf("binary file without hunks should show its header, got %q %v", bin.Path, bin.Body())
	}
}

func TestBuildSplitPairsChangesWithLineNumbers(t *testing.T) {
	a := parseDiff(sampleDiff)[0]
	sd := a.Split()

	type side struct {
		num  int
		text string
	}
	want := []struct {
		header      bool
		left, right side
	}{
		{header: true},
		{left: side{1, "package a"}, right: side{1, "package a"}},
		{left: side{2, "var x = 1"}, right: side{2, "var x = 2"}},
		{right: side{3, "var y = 3"}},
		{header: true},
		{left: side{10, "    return"}, right: side{11, "    return nil"}},
	}
	if len(sd.rows) != len(want) {
		t.Fatalf("want %d rows, got %d", len(want), len(sd.rows))
	}
	for i, w := range want {
		r := sd.rows[i]
		if (r.header != "") != w.header ||
			r.left.num != w.left.num || r.left.text != w.left.text ||
			r.right.num != w.right.num || r.right.text != w.right.text {
			t.Errorf("row %d: got %+v, want %+v", i, r, w)
		}
	}
	if len(sd.hunkStarts) != 2 || sd.hunkStarts[1] != 4 {
		t.Errorf("hunk starts: got %v", sd.hunkStarts)
	}
	// src maps each row back to the unified line so toggling keeps the scroll position.
	if body := a.Body(); body[sd.rows[3].src] != "+var y = 3" {
		t.Errorf("row 3 src points at %q", body[sd.rows[3].src])
	}
}

func TestHighlightedKeepsEachLineAligned(t *testing.T) {
	f := parseDiff(`diff --git a/x.go b/x.go
--- a/x.go
+++ b/x.go
@@ -1,4 +1,5 @@
 /* a comment
-   spanning */
+   spanning
+   lines */
 var s = ` + "`multi" + `
-old` + "`" + `
+new` + "`" + `
`)[0]
	body, hl := f.Body(), f.Highlighted()
	for i, l := range body {
		want := ""
		if !strings.HasPrefix(l, "@@") && l != "" {
			want = l[1:]
		}
		if got := ansi.Strip(hl[i]); got != want {
			t.Errorf("line %d: got %q, want %q", i, got, want)
		}
	}
}

func TestRefineTokensAddsDetailToCoarseLexers(t *testing.T) {
	src := "var e = QueryOver.Of<Entry>().Where(x => x.Id == 1 && a < b && c > (d)); var s = new Builder();\n"
	toks, err := tokenise(chroma.Coalesce(lexers.Match("a.cs")), src)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]chroma.TokenType{}
	for _, tok := range toks {
		got[tok.Value] = tok.Type
	}
	want := map[string]chroma.TokenType{
		"QueryOver": chroma.NameClass, "Of": chroma.NameFunction, "Entry": chroma.NameClass,
		"Where": chroma.NameFunction, "Id": chroma.NameProperty, "==": chroma.Operator,
		"=>": chroma.Operator, "&&": chroma.Operator, "c": chroma.Name, "Builder": chroma.NameClass,
	}
	for v, typ := range want {
		if got[v] != typ {
			t.Errorf("%q: got %s, want %s", v, got[v], typ)
		}
	}

	toks, _ = tokenise(chroma.Coalesce(lexers.Match("a.go")), "x := strings.Builder{}\n")
	for _, tok := range toks {
		if tok.Value == "Builder" && tok.Type == chroma.NameClass {
			t.Error("Go has no PascalCase-type convention")
		}
	}
}

func TestVueHighlighting(t *testing.T) {
	types := func(src string) map[string]chroma.TokenType {
		toks, err := tokenise(chroma.Coalesce(matchLexer("App.vue")), src)
		if err != nil {
			t.Fatal(err)
		}
		var joined strings.Builder
		got := map[string]chroma.TokenType{}
		for _, tok := range toks {
			joined.WriteString(tok.Value)
			got[strings.TrimSpace(tok.Value)] = tok.Type
		}
		if joined.String() != src {
			t.Fatalf("tokens don't reproduce the source:\n%q\n%q", joined.String(), src)
		}
		return got
	}
	check := func(got map[string]chroma.TokenType, want map[string]chroma.TokenType) {
		t.Helper()
		for v, typ := range want {
			if got[v] != typ {
				t.Errorf("%q: got %s, want %s", v, got[v], typ)
			}
		}
	}

	check(types(`<template>
  <div :class="{ active: isOn }" @click.stop="save(item)">{{ user.name }}</div>
</template>
<script setup lang="ts">
const store = useStore()
</script>
<style lang="scss">
.btn { color: red; }
</style>
`), map[string]chroma.TokenType{
		"div": chroma.NameTag, "@click.stop": chroma.NameAttribute, "isOn": chroma.NameOther,
		"save": chroma.NameFunction, "name": chroma.NameProperty, "</": chroma.Punctuation,
		"useStore": chroma.NameFunction, ".btn": chroma.NameClass,
	})

	// A hunk starting inside a multi-line tag, and one inside <script>.
	check(types("    :label=\"user.name\"\n  />\n"), map[string]chroma.TokenType{
		":label": chroma.NameAttribute, "name": chroma.NameProperty, "/>": chroma.Punctuation,
	})
	check(types("  return a.b(c)\n}\n</script>\n"), map[string]chroma.TokenType{
		"return": chroma.Keyword, "b": chroma.NameFunction,
	})
}

func TestRefineTokensKeepsMarkupTagsAsPunctuation(t *testing.T) {
	toks, _ := tokenise(chroma.Coalesce(lexers.Match("a.tsx")), "return <Foo bar={a > b}>{y}</Foo> && x < y\n")
	var ops []string
	for _, tok := range toks {
		if tok.Type == chroma.Operator {
			ops = append(ops, tok.Value)
		}
	}
	if want := []string{"=", ">", "&&", "<"}; !slices.Equal(ops, want) {
		t.Errorf("operators %q, want %q", ops, want)
	}
}

func TestWordDiffMarksOnlyChangedWords(t *testing.T) {
	ea, eb, ok := wordDiff("var timeout = 30;", "var timeout = 60;")
	if !ok {
		t.Fatal("similar lines should get word emphasis")
	}
	marked := func(s string, flags []bool) string {
		var out []rune
		for i, r := range []rune(s) {
			if flags[i] {
				out = append(out, r)
			}
		}
		return string(out)
	}
	if got := marked("var timeout = 30;", ea); got != "30" {
		t.Errorf("old side: marked %q, want %q", got, "30")
	}
	if got := marked("var timeout = 60;", eb); got != "60" {
		t.Errorf("new side: marked %q, want %q", got, "60")
	}

	if _, _, ok := wordDiff("return result;", "LogTimings(elapsed, total);"); ok {
		t.Error("rewritten lines should not get word emphasis")
	}
}

func TestWrapTextFillsWidthWithMarkers(t *testing.T) {
	segs := wrapText(strings.Repeat("abcdefghij", 3), 12, fillStyle(' '))
	want := []string{"abcdefghija↵", "bcdefghijab↵", "cdefghij    "}
	if len(segs) != len(want) {
		t.Fatalf("got %d lines %q", len(segs), segs)
	}
	for i := range want {
		if got := ansi.Strip(segs[i]); got != want[i] {
			t.Errorf("line %d: got %q, want %q", i, got, want[i])
		}
	}

	long := wrapText(strings.Repeat("x", 1000), 10, fillStyle(' '))
	if len(long) != maxWrapLines || !strings.HasSuffix(ansi.Strip(long[len(long)-1]), "…") {
		t.Errorf("very long lines should be capped at %d lines ending in …, got %d", maxWrapLines, len(long))
	}
}

func TestScrollThumb(t *testing.T) {
	if _, size := (scroll{0, 10, 10}).thumb(20); size != 0 {
		t.Errorf("no scrollbar when everything fits, got size %d", size)
	}
	if start, size := (scroll{0, 25, 100}).thumb(20); start != 0 || size != 5 {
		t.Errorf("top: got start=%d size=%d, want 0,5", start, size)
	}
	if start, size := (scroll{75, 25, 100}).thumb(20); start != 15 || size != 5 {
		t.Errorf("bottom: got start=%d size=%d, want 15,5", start, size)
	}
	if _, size := (scroll{0, 1, 10000}).thumb(20); size != 1 {
		t.Errorf("thumb should be at least one row, got %d", size)
	}
}

func TestHunkHeaderBox(t *testing.T) {
	f := &FileDiff{Path: "Service.cs"}
	lines := f.hunkHeaderLines("@@ -359,49 +421,39 @@ private int GetNextDataId(int amount)", false, 80)
	label := "│ 421: private int GetNextDataId(int amount) │"
	bar := strings.Repeat("─", len([]rune(label))-2)
	want := []string{"", "┌" + bar + "┐", label, "└" + bar + "┘"}
	for i := range want {
		if got := ansi.Strip(lines[i]); got != want[i] {
			t.Errorf("line %d: got %q, want %q", i, got, want[i])
		}
	}
	if first := f.hunkHeaderLines("@@ -1,3 +1,4 @@", true, 80); len(first) != 3 || ansi.Strip(first[1]) != "│ 1: │" {
		t.Errorf("first hunk should have no spacer and just the line number, got %q", first)
	}
}

func TestPickerListsCurrentReviewersFirstForReRequest(t *testing.T) {
	p := &reviewerPicker{
		prs: []PR{{Reviewers: []reviewer{{"anna", "PENDING"}, {"tobias", "CHANGES_REQUESTED"}}}},
		results: []candidate{
			{value: "tobias", label: "tobias", note: "Tobias E"},
			{value: "@copilot", label: "Copilot", note: "AI review"},
		},
	}
	var got []string
	for _, c := range p.items() {
		got = append(got, c.label+" | "+c.note)
	}
	want := []string{"anna | ⏳ requested", "tobias | ✗ changes requested · re-request", "Copilot | AI review"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got %q, want %q", got, want)
	}

	multi := &reviewerPicker{prs: []PR{
		{Reviewers: []reviewer{{"anna", "APPROVED"}, {"Copilot", "PENDING"}}},
		{Reviewers: []reviewer{{"anna", "PENDING"}}},
	}}
	items := multi.items()
	if len(items) != 2 || items[0].note != "⏳ requested 2/2" || items[1].value != "@copilot" || items[1].note != "⏳ requested 1/2" {
		t.Errorf("across PRs, notes should count PRs and Copilot should map to @copilot: %+v", items)
	}
}

func TestCheckNotificationsReadsStatusDespiteGhExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake gh is a shell script")
	}
	bin := t.TempDir()
	fake := `#!/bin/sh
case "$*" in
  *If-None-Match*) printf 'HTTP/2.0 304 Not Modified\r\nEtag: W/"old"\r\nX-Poll-Interval: 90\r\n\r\n'; echo "gh: HTTP 304" >&2; exit 1 ;;
  *) printf 'HTTP/2.0 200 OK\r\nEtag: W/"new"\r\nX-Poll-Interval: 60\r\n\r\n[]' ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	res, err := checkNotifications(t.Context(), "")
	if err != nil || !res.changed || res.etag != `W/"new"` || res.poll != time.Minute {
		t.Fatalf("first check: got %+v err=%v", res, err)
	}
	res, err = checkNotifications(t.Context(), `W/"old"`)
	if err != nil || res.changed || res.etag != `W/"old"` || res.poll != 90*time.Second {
		t.Fatalf("304 should mean unchanged, not an error: got %+v err=%v", res, err)
	}
}

func TestNotifCheckOnlyRefreshesWhenSomethingChanged(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := newModel(time.Minute, "", false)
	m.fetching, m.lastFetch = false, time.Now() // the startup fetch has finished
	send := func(res notifResult) {
		nm, _ := m.Update(notifMsg{res: res})
		m = nm.(model)
	}

	send(notifResult{changed: true, etag: "a"})
	if m.fetching {
		t.Error("the first check only records the ETag; startup already fetched")
	}
	send(notifResult{changed: false, etag: "a"})
	if m.fetching {
		t.Error("unchanged notifications must not trigger a full refresh")
	}
	send(notifResult{changed: true, etag: "b"})
	if !m.fetching || m.etag != "b" {
		t.Errorf("new notifications should trigger a full refresh (fetching=%v etag=%q)", m.fetching, m.etag)
	}

	m.fetching, m.lastFetch = false, time.Now().Add(-fullRefreshEvery)
	send(notifResult{changed: false, etag: "b"})
	if !m.fetching {
		t.Error("a full refresh is still due after fullRefreshEvery")
	}
}

func TestBuildTreeCompressesAndOrdersLikeLazygit(t *testing.T) {
	files := []*FileDiff{
		{Path: "packages/app/src/dev.ts", Add: 1, Status: 'M'},
		{Path: "packages/app/src/components/shared/ErrorMessage.vue", Add: 2, Status: 'A'},
		{Path: "packages/app/src/components/sections/Create/_CreateNode.vue", Del: 3, Status: 'M'},
	}
	root := buildTree(files)
	var got []string
	for _, r := range root.rows(func(string) bool { return false }) {
		got = append(got, strings.Repeat("  ", r.depth)+r.node.name)
	}
	want := []string{
		"packages/app/src",
		"  components",
		"    sections/Create",
		"      _CreateNode.vue",
		"    shared",
		"      ErrorMessage.vue",
		"  dev.ts",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("tree:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if root.add != 3 || root.del != 3 || len(root.files) != 3 || root.files[2].Path != "packages/app/src/dev.ts" {
		t.Errorf("root should total all files in tree order, got +%d -%d %d files", root.add, root.del, len(root.files))
	}

	collapsed := root.rows(func(p string) bool { return p == "packages/app/src/components" })
	if len(collapsed) != 3 {
		t.Errorf("collapsing components should hide its 4 rows, got %d rows", len(collapsed))
	}
	if r := buildTree([]*FileDiff{{Path: "a.go"}, {Path: "b/c.go"}}); r.name != "/" || len(r.files) != 2 {
		t.Errorf("files without a common directory get a / root, got %q", r.name)
	}
}

func TestDiffDocSpansFilesWithHeaders(t *testing.T) {
	files := parseDiff(sampleDiff)[:2] // a.go: 8 body lines, 2 hunks; old.txt: 2 lines, 1 hunk
	d := newDoc(files, true, false)
	if d.total != 1+8+1+2 {
		t.Fatalf("total rows: got %d", d.total)
	}
	if fi, row := d.locate(9); fi != 1 || row != -1 {
		t.Errorf("row 9 should be old.txt's header, got file %d row %d", fi, row)
	}
	if fi, row := d.locate(11); fi != 1 || row != 1 {
		t.Errorf("row 11 should be old.txt row 1, got file %d row %d", fi, row)
	}
	want := []int{0, 1, 6, 9, 10} // header, hunk, hunk, header, hunk
	if got := d.hunks(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("n/N stops: got %v, want %v", got, want)
	}
}

func TestBulkReviewSelectionAndPartialFailure(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	pr := func(url, title string, mine bool) PR { return PR{URL: url, Title: title, Mine: mine} }
	m := newModel(time.Minute, "", true)
	m.prs = []PR{
		pr("a", "PROJ-12: Bump dependency", false),
		pr("b", "PROJ-12: Bump dependency", false),
		pr("c", "PROJ-34: Something else", false),
		pr("d", "PROJ-12: Bump dependency", true),
	}

	m.selectSameTitle()
	if len(m.selected) != 2 || !m.selected["a"] || !m.selected["b"] {
		t.Fatalf("* should select the review requests with the same title, got %v", m.selected)
	}
	m.selected["d"] = true
	targets, skipped := m.reviewTargets(reviewApprove, m.prs[2])
	if len(targets) != 2 || skipped != 1 {
		t.Fatalf("approve should target the selection minus your own PR, got %d targets, %d skipped", len(targets), skipped)
	}
	m.openModal(reviewApprove, targets)

	nm, _ := m.Update(reviewDoneMsg{prs: targets, kind: reviewApprove, failed: map[string]error{"b": errors.New("boom")}})
	m = nm.(model)
	if m.selected["a"] || !m.selected["b"] {
		t.Errorf("succeeded PRs leave the selection, failed ones stay: %v", m.selected)
	}
	if m.modal == nil || len(m.modal.prs) != 1 || m.modal.prs[0].URL != "b" {
		t.Errorf("the dialog should stay open with just the failed PR for a retry")
	}

	m.selectSameTitle() // cursor is on "a"; "a" is unselected, so this selects a and b again
	m.selectSameTitle() // all selected now, so this deselects them
	if m.selected["a"] || m.selected["b"] {
		t.Errorf("* again should deselect, got %v", m.selected)
	}
}

func TestRepliesAndReplyNotifications(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	at := func(min int) time.Time { return time.Date(2026, 11, 20, 12, min, 0, 0, time.UTC) }
	c := &conversation{Viewer: "me", Threads: []thread{
		{ID: "t1", Comments: []comment{
			{Author: "oden", CreatedAt: at(0)}, // before my comment: not a reply
			{Author: "me", CreatedAt: at(1)},
			{Author: "copilot-pull-request-reviewer", CreatedAt: at(2)}, // bots don't count
			{Author: "oden", CreatedAt: at(3), Body: "Yes, we use it"},
		}},
		{ID: "t2", Comments: []comment{{Author: "erik", CreatedAt: at(4)}}}, // I'm not in it
	}}
	if r := c.replies(); len(r) != 1 || r[0].Body != "Yes, we use it" {
		t.Fatalf("replies: got %+v", r)
	}
	if c.unseen(at(2)) != 1 || c.unseen(at(3)) != 0 {
		t.Error("unseen should count replies after the read marker")
	}

	pr := PR{URL: "u"}
	convs := map[string]*conversation{"u": c}
	if fresh, _ := reconcileReplies([]PR{pr}, convs); len(fresh) != 0 {
		t.Fatalf("existing replies are recorded silently the first time, got %d", len(fresh))
	}
	c.Threads[0].Comments = append(c.Threads[0].Comments, comment{Author: "oden", CreatedAt: at(5), Body: "Also…"})
	fresh, st := reconcileReplies([]PR{pr}, convs)
	if len(fresh) != 1 || fresh[0].comment.Body != "Also…" {
		t.Fatalf("a new reply should be notified once, got %+v", fresh)
	}
	if st.ReplySeen["u"] != at(3) {
		t.Errorf("notifying must not mark the reply read")
	}
	if fresh, _ := reconcileReplies([]PR{pr}, convs); len(fresh) != 0 {
		t.Errorf("already-notified replies must not notify again")
	}

	quiet := &conversation{Viewer: "me", Threads: []thread{{Comments: []comment{{Author: "me", CreatedAt: at(1)}}}}}
	reconcileReplies([]PR{{URL: "q"}}, map[string]*conversation{"q": quiet})
	quiet.Threads[0].Comments = append(quiet.Threads[0].Comments, comment{Author: "anna", CreatedAt: at(9)})
	if fresh, _ := reconcileReplies([]PR{{URL: "q"}}, map[string]*conversation{"q": quiet}); len(fresh) != 1 {
		t.Errorf("the first reply on a PR without replies yet should notify, got %d", len(fresh))
	}
}

func TestThreadsSortByMostRecentComment(t *testing.T) {
	at := func(min int) time.Time { return time.Date(2026, 11, 20, 12, min, 0, 0, time.UTC) }
	c := &conversation{Viewer: "me", Threads: []thread{
		{ID: "mine", Comments: []comment{{Author: "bot", CreatedAt: at(0)}, {Author: "me", CreatedAt: at(1)}}},
		{ID: "theirs", Comments: []comment{{Author: "anders", CreatedAt: at(5)}}},
	}}
	sortThreads(c)
	if c.Threads[0].ID != "theirs" {
		t.Errorf("the newest thread should come first, even if you're not in it; got %q", c.Threads[0].ID)
	}
}

func TestEmojiSequencesDontOverflowTerminalsWithoutGraphemeClustering(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// How xterm.js-like terminals measure: every code point on its own.
	termWidth := func(line string) int {
		n := 0
		for _, r := range ansi.Strip(line) {
			n += runewidth.RuneWidth(r)
		}
		return n
	}
	check := func(label string, m model) {
		t.Helper()
		for i, l := range strings.Split(m.View(), "\n") {
			if w := termWidth(l); w != m.width {
				t.Errorf("%s: line %d is %d columns wide on screen, want %d: %q", label, i, w, m.width, ansi.Strip(l))
			}
		}
	}

	pr := PR{URL: "u", Number: 556, Title: "migrate 🧑‍💻 from sem"}
	m := newModel(time.Minute, "", false)
	m.fetching = false
	m.prs = []PR{pr}
	m.convs = map[string]*conversation{"u": {Viewer: "me", Threads: []thread{{Comments: []comment{
		{Author: "me", Body: "andänvder vi denna?"},
		{Author: "oden", Body: "Yes 👍🏽 the whole 👨‍👩‍👧 uses it ❤️"},
	}}}}}
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = nm.(model)
	check("comments pane", m)

	m.openReply(pr, m.convs["u"].Threads[0])
	for _, r := range "ah okey 👍🏽" {
		nm, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = nm.(model)
	}
	check("reply, cursor at the end", m)
	nm, _ = m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	m = nm.(model)
	check("reply, cursor inside the emoji", m)
	if got := m.modal.ta.Value(); got != "ah okey 👍🏽" {
		t.Errorf("the reply must be posted as typed, got %q", got)
	}
}

func TestShiftJKInFilesScrollsTheDiff(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	pr := PR{URL: "u"}
	m := newModel(time.Minute, "", false)
	m.prs = []PR{pr}
	m.diffs["u"] = &diffEntry{files: parseDiff(sampleDiff)}
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 12})
	m = nm.(model)
	m.focus = focusFiles
	key := func(k string) {
		nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
		m = nm.(model)
	}
	key("J")
	key("J")
	if m.diffY != 2 || m.fileCur != 0 || m.focus != focusFiles {
		t.Fatalf("J should scroll the diff and stay in the tree: diffY=%d fileCur=%d focus=%d", m.diffY, m.fileCur, m.focus)
	}
	key("K")
	if m.diffY != 1 {
		t.Errorf("K should scroll back up, diffY=%d", m.diffY)
	}
}

func TestHeaderNamesThePRWhileInItsDiff(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	pr := PR{URL: "u", Number: 558, Title: "PROJ-56: Lägg till stöd för fullskärmsläge i lådan"}
	pr.Repository.NameWithOwner = "acme/web"
	pr.Author.Login = "oden"
	m := newModel(time.Minute, "", false)
	m.prs = []PR{pr}
	m.width = 90
	if h := m.viewHeader(); strings.Contains(h, "PROJ-56") {
		t.Errorf("the PR list header shouldn't name the PR: %q", h)
	}
	m.focus = focusDiff
	h := ansi.Strip(m.viewHeader())
	if !strings.Contains(h, "PROJ-56: Lägg") || !strings.Contains(h, "…") || !strings.Contains(h, "acme/web#558 · oden") {
		t.Errorf("the diff header should show the (shortened) title, ref and author: %q", h)
	}
}

func TestUpdateNoticeOnlyForNewerReleases(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	defer func(v string) { version = v }(version)
	for _, c := range []struct {
		running, latest string
		want            bool
	}{
		{"0.1.0", "v0.2.0", true},
		{"v0.2.0", "v0.2.0", false},
		{"0.3.0", "v0.2.0", false},
		{"0.0.0-SNAPSHOT-e00e453", "v0.2.0", false}, // snapshot builds never nag
		{"dev", "v0.2.0", false},
		{"0.1.0", "", false},
	} {
		version = c.running
		if got := updateAvailable(releaseVersion(), c.latest); got != c.want {
			t.Errorf("running %s, latest %q: got %v", c.running, c.latest, got)
		}
	}

	version = "0.1.0"
	m := newModel(time.Minute, "", false)
	m.width = 120
	if m.checkVersion() == nil {
		t.Fatal("a release build that never checked should check")
	}
	if m.checkVersion() != nil {
		t.Error("only one check at a time")
	}
	m = m.applyVersion(versionMsg{latest: "v0.2.0"})
	if h := ansi.Strip(m.viewHeader()); !strings.Contains(h, "↑ v0.2.0 available") {
		t.Errorf("header should announce the update: %q", h)
	}
	if m.checkVersion() != nil {
		t.Error("the next check should wait a day")
	}
	if f := ansi.Strip(m.viewFooter()); !strings.HasSuffix(f, " v0.1.0 ") || ansi.StringWidth(f) != m.width {
		t.Errorf("the footer should end with the version at the right edge: %q", f)
	}
}

func lineCommentModel(t *testing.T, split bool) model {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	pr := PR{URL: "u", Number: 7}
	pr.Repository.NameWithOwner = "o/r"
	m := newModel(time.Minute, "", false)
	m.fetching, m.split = false, split
	m.prs = []PR{pr}
	m.diffs["u"] = &diffEntry{files: parseDiff(sampleDiff)[:1], head: "abc123"} // src/a.go
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = nm.(model)
	m.focus, m.fileCur = focusFiles, 1 // the file row, below its "src" directory
	return m
}

func TestLineCursorAndCommentTargets(t *testing.T) {
	// a.go unified rows: 0 @@, 1 " package a", 2 "-var x = 1", 3 "+var x = 2",
	// 4 "+var y = 3", 5 @@, 6 "-return", 7 "+return nil"
	m := lineCommentModel(t, false)
	key := func(k string) {
		msg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		if k == "esc" {
			msg = tea.KeyMsg{Type: tea.KeyEsc}
		}
		nm, _ := m.Update(msg)
		m = nm.(model)
	}
	target := func() string {
		d := m.selectedDoc()
		tg, err := m.commentTarget(d)
		if err != nil {
			return "error: " + err.Error()
		}
		return tg.String()
	}

	key("l")
	if m.focus != focusDiff || m.cursor != 1 {
		t.Fatalf("entering the diff should put the cursor on the first line, not the hunk header: cursor=%d", m.cursor)
	}
	if got := target(); got != "src/a.go:1 (new)" {
		t.Errorf("context line: %s", got)
	}
	key("j")
	if got := target(); got != "src/a.go:2 (old)" {
		t.Errorf("removed line: %s", got)
	}
	key("V")
	key("j")
	key("j")
	if got := target(); got != "src/a.go:old 2 – new 3" {
		t.Errorf("removed-to-added range: %s", got)
	}
	key("j") // would cross into the next hunk
	if a, b := m.selection(); a != 2 || b != 4 {
		t.Errorf("selection must stay in its hunk, got rows %d–%d", a, b)
	}
	key("esc")
	key("j")
	if m.cursor != 6 {
		t.Errorf("j should skip the hunk header, cursor=%d", m.cursor)
	}
	key("esc")
	if m.focus != focusPRs {
		t.Errorf("esc outside visual mode should jump to the PR list, focus=%d", m.focus)
	}
	for _, f := range []focus{focusComments, focusFiles} {
		m.focus = f
		key("esc")
		if m.focus != focusPRs {
			t.Errorf("esc from pane %d should jump to the PR list, focus=%d", f, m.focus)
		}
	}

	s := lineCommentModel(t, true)
	s.focus = focusDiff
	d := s.selectedDoc()
	// split rows: 0 @@, 1 (1|1), 2 (-2|+2), 3 (·|+3), 4 @@, 5 (-10|+11)
	s.cursor = 3
	s.side = 'L'
	if tg, _ := s.commentTarget(d); tg.String() != "src/a.go:3 (new)" {
		t.Errorf("an empty side should fall back to the other: %s", tg)
	}
	s.cursor, s.visual, s.visualFrom = 3, true, 1
	s.side = 'R'
	if got := s.selectedText(d, "RIGHT"); strings.Join(got, "|") != "package a|var x = 2|var y = 3" {
		t.Errorf("suggestion text: %q", got)
	}
}

func TestDraftCommentFlowAndReviewRequest(t *testing.T) {
	m := lineCommentModel(t, false)
	send := func(msg tea.Msg) {
		nm, _ := m.Update(msg)
		m = nm.(model)
	}
	runes := func(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }
	send(runes("l"))
	send(runes("j"))
	send(runes("j")) // "+var x = 2", new line 2
	send(runes("c"))
	if m.modal == nil || m.modal.kind != reviewInline {
		t.Fatal("c in the diff should open the inline comment dialog")
	}
	for _, r := range "use a const" {
		send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	send(tea.KeyMsg{Type: tea.KeyCtrlS})
	ds := m.st.Drafts["u"]
	if m.modal != nil || len(ds) != 1 || ds[0].Line != 2 || ds[0].Side != "RIGHT" || ds[0].Commit != "abc123" {
		t.Fatalf("ctrl+s should save a draft on new line 2 at the diff's commit, got %+v", ds)
	}
	if st, _ := loadState(); len(st.Drafts["u"]) != 1 {
		t.Error("drafts must survive a restart")
	}
	d := m.selectedDoc()
	if notes := m.rowNotes(d, m.cursor, 100); len(notes) != 1 || !strings.Contains(ansi.Strip(notes[0]), "✎ draft: use a const") {
		t.Errorf("the draft should show under its line, got %q", notes)
	}

	send(runes("c")) // same line again: edit the draft
	if m.modal.editDraft != 0 || m.modal.ta.Value() != "use a const" {
		t.Error("c on a line with a draft should edit it")
	}
	send(tea.KeyMsg{Type: tea.KeyEsc})

	req := newReviewRequest(reviewApprove, "", m.st.Drafts["u"])
	got, _ := json.Marshal(req)
	want := `{"commit_id":"abc123","event":"APPROVE","comments":[{"path":"src/a.go","line":2,"side":"RIGHT","body":"use a const"}]}`
	if string(got) != want {
		t.Errorf("review request:\n got %s\nwant %s", got, want)
	}

	send(runes("D"))
	if len(m.st.Drafts["u"]) != 0 {
		t.Error("D should delete the draft on the cursor line")
	}
}

func TestReviewThreadsShowUnderTheirLineAndOpenOnEnter(t *testing.T) {
	m := lineCommentModel(t, false)
	m.convs = map[string]*conversation{"u": {Viewer: "me", Threads: []thread{
		{Comments: []comment{{Author: "anna", Body: "general"}}},
		{ID: "T1", Path: "src/a.go", Side: "RIGHT", Line: 2, Comments: []comment{
			{Author: "oden", Body: "Why 2?\nmore text"}, {Author: "me", Body: "because"},
		}},
	}}}
	m.focus = focusDiff
	d := m.selectedDoc()
	notes := m.rowNotes(d, 3, 100) // "+var x = 2" is new line 2
	if len(notes) != 1 || ansi.Strip(notes[0]) != "   💬 oden: Why 2?  (+1)" {
		t.Fatalf("thread note: %q", notes)
	}
	if len(m.rowNotes(d, 2, 100)) != 0 {
		t.Error("a RIGHT-side thread must not show on the removed (old) line 2")
	}

	m.convs["u"].Threads[1].Comments[0].Body = "This master event is logged before every internal commit in the loop, so it shows up twice."
	wrapped := m.rowNotes(d, 3, 40)
	if len(wrapped) < 2 || !strings.Contains(ansi.Strip(strings.Join(wrapped, " ")), "shows up twice.") {
		t.Errorf("long notes should wrap, not be cut: %q", wrapped)
	}
	for _, l := range wrapped {
		if ansi.StringWidth(l) > 40 {
			t.Errorf("note line wider than the pane: %q", l)
		}
	}
	m.split = true
	d = m.selectedDoc()
	for _, l := range m.rowNotes(d, 2, 100) { // the -x / +x pair in side-by-side
		left, right, _ := strings.Cut(ansi.Strip(l), "│")
		if strings.TrimSpace(left) != "" || strings.TrimSpace(right) == "" {
			t.Errorf("a new-side note belongs in the right column: %q", ansi.Strip(l))
		}
	}
	m.split = false
	d = m.selectedDoc()
	m.cursor = 3
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nm.(model)
	if m.focus != focusComments || m.convCur != 1 {
		t.Errorf("enter should open that thread in the comments pane: focus=%d thread=%d", m.focus, m.convCur)
	}
}

func TestResolvedThreadsFoldInTheCommentsPane(t *testing.T) {
	m := lineCommentModel(t, false)
	m.convs = map[string]*conversation{"u": {Viewer: "me", Threads: []thread{
		{ID: "T1", Path: "src/a.go", Side: "RIGHT", Line: 2, Resolved: true, Comments: []comment{
			{Author: "oden", Body: "resolved body"}, {Author: "me", Body: "fixed"},
		}},
		{ID: "T2", Path: "src/a.go", Line: 3, Comments: []comment{{Author: "anna", Body: "open body"}}},
	}}}
	m.focus, m.convCur = focusComments, 0
	key := func(k string) {
		nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
		m = nm.(model)
	}
	view := func() string { return ansi.Strip(m.View()) }

	v := view()
	if strings.Contains(v, "resolved body") || !strings.Contains(v, "▸ src/a.go:2 · ✓ resolved · 2 comments") {
		t.Errorf("a resolved thread should fold to one line:\n%s", v)
	}
	if !strings.Contains(v, "open body") || !strings.Contains(v, "2 threads, 1 resolved") {
		t.Errorf("open threads stay unfolded and the title counts resolved ones:\n%s", v)
	}
	key("z")
	if v := view(); !strings.Contains(v, "resolved body") || !strings.Contains(v, "▾ src/a.go:2") {
		t.Errorf("z should unfold the selected resolved thread:\n%s", v)
	}
	key("z")
	if strings.Contains(view(), "resolved body") {
		t.Error("z again should fold it")
	}
	key("Z")
	if !strings.Contains(view(), "resolved body") {
		t.Error("Z should unfold every resolved thread")
	}
	key("z")
	if strings.Contains(view(), "resolved body") {
		t.Error("z should fold one thread after Z")
	}
	key("Z")
	if strings.Contains(view(), "resolved body") {
		t.Error("Z again should fold them all")
	}

	m.focus, m.cursor = focusDiff, 3 // "+var x = 2", T1's line
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nm.(model)
	if m.focus != focusComments || m.convCur != 0 || !strings.Contains(view(), "resolved body") {
		t.Errorf("opening a resolved thread from the diff should unfold it: focus=%d thread=%d", m.focus, m.convCur)
	}
}

func TestHeaderLookalikesInsideHunksAreContent(t *testing.T) {
	f := parseDiff(`diff --git a/q.sql b/q.sql
--- a/q.sql
+++ b/q.sql
@@ -1,2 +1,2 @@
--- old comment
+++ b/not-a-path
 select 1;
`)[0]
	if f.Path != "q.sql" || f.Add != 1 || f.Del != 1 {
		t.Errorf("got path=%q +%d -%d, want q.sql +1 -1", f.Path, f.Add, f.Del)
	}

	deleted := &FileDiff{Path: "Gone.cs"}
	if got := ansi.Strip(deleted.hunkHeaderLines("@@ -1,11 +0,0 @@", true, 40)[1]); got != "│ 1: │" {
		t.Errorf("a deleted file's hunk should show its old start line, got %q", got)
	}
}

func TestWindowsLineEndingsAndControlCharsDontReachTheTerminal(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	raw := "diff --git a/viewNode.less b/viewNode.less\n--- a/viewNode.less\n+++ b/viewNode.less\n" +
		"@@ -1,3 +0,0 @@\n-\ufeffdiv#btnAddPeriod {\r\n-    cursor: pointer;\r\n-    color: \x1b[31mred;\r\n"
	f := parseDiff(raw)[0]
	for _, l := range f.Body() {
		if strings.ContainsAny(l, "\r\x1b\ufeff") {
			t.Errorf("control characters left in %q", l)
		}
	}
	if got := f.Body()[3]; got != "-    color: \ufffd[31mred;" {
		t.Errorf("an escape code in a file should show as �, got %q", got)
	}

	pr := PR{URL: "u"}
	m := newModel(time.Minute, "", false)
	m.fetching = false
	m.prs = []PR{pr}
	m.diffs["u"] = &diffEntry{files: []*FileDiff{f}}
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 90, Height: 16})
	m = nm.(model)
	m.focus, m.fileCur = focusDiff, 1
	for _, split := range []bool{false, true} {
		m.split = split
		v := m.View()
		if strings.Contains(v, "\r") {
			t.Fatalf("split=%v: a carriage return reached the screen", split)
		}
		for i, l := range strings.Split(v, "\n") {
			if w := ansi.StringWidth(l); w != 90 {
				t.Errorf("split=%v line %d: width %d", split, i, w)
			}
		}
	}
}

func TestReconcileNotifiesOnlyNewPRsAfterFirstRun(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	pr := func(url string) PR { return PR{URL: url} }

	fresh, _, err := reconcile([]PR{pr("a"), pr("b")})
	if err != nil || len(fresh) != 0 {
		t.Fatalf("first run should seed silently, got %v err=%v", fresh, err)
	}

	fresh, _, _ = reconcile([]PR{pr("a"), pr("b"), pr("c")})
	if len(fresh) != 1 || fresh[0].URL != "c" {
		t.Fatalf("want only c to be new, got %v", fresh)
	}

	fresh, _, _ = reconcile([]PR{pr("a"), pr("b"), pr("c")})
	if len(fresh) != 0 {
		t.Fatalf("already-notified PRs must not notify again, got %v", fresh)
	}

	// b drops out (reviewed) and is re-requested later: notify again.
	reconcile([]PR{pr("a"), pr("c")})
	fresh, _, _ = reconcile([]PR{pr("a"), pr("b"), pr("c")})
	if len(fresh) != 1 || fresh[0].URL != "b" {
		t.Fatalf("re-requested PR should notify again, got %v", fresh)
	}

	reviewed := pr("d")
	reviewed.MyReview = "COMMENTED"
	if fresh, _, _ = reconcile([]PR{pr("a"), pr("b"), pr("c"), reviewed}); len(fresh) != 0 {
		t.Errorf("a PR you already reviewed must not notify as a new request, got %v", fresh)
	}
}

func TestReviewedPRsStayUntilAnyoneApproves(t *testing.T) {
	var resp struct {
		Data struct {
			Search struct {
				Nodes []*trackedPR `json:"nodes"`
			} `json:"search"`
		} `json:"data"`
	}
	raw := `{"data":{"search":{"nodes":[
	  {"url":"commented","state":"OPEN","viewerLatestReview":{"state":"COMMENTED"},
	   "latestOpinionatedReviews":{"nodes":[{"state":"CHANGES_REQUESTED","author":{"login":"anna"}}]}},
	  {"url":"approved-by-other","state":"OPEN","viewerLatestReview":{"state":"COMMENTED"},
	   "latestOpinionatedReviews":{"nodes":[{"state":"APPROVED","author":{"login":"anna"}}]}},
	  {"url":"merged","state":"MERGED","viewerLatestReview":{"state":"COMMENTED"}},
	  {"url":"never-reviewed","state":"OPEN"},
	  null]}}}`
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, tp := range resp.Data.Search.Nodes {
		if tp.stillPending() {
			kept = append(kept, tp.URL+"="+tp.MyReview)
		}
	}
	if strings.Join(kept, " ") != "commented=COMMENTED" {
		t.Errorf("only open, reviewed and unapproved PRs stay, got %v", kept)
	}
}

func TestGitHubTextCantSendEscapeSequences(t *testing.T) {
	type thread struct {
		Path     string
		DiffHunk string
		Comments []*struct{ Body string }
	}
	var got struct {
		Title   string
		Threads []thread
		Names   map[string]string
		Raw     json.RawMessage
	}
	evil := `"a\u001b]52;c;Y3VybCBldmlsfHNo\u0007b\u009b31m\u202eevil\u2066"`
	data := `{"Title":` + evil + `,"Threads":[{"Path":` + evil + `,"DiffHunk":` + evil + `,"Comments":[{"Body":` + evil + `}]}],"Names":{"x":` + evil + `},"Raw":{"k":1}}`
	if err := decodeGitHub([]byte(data), &got); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{got.Title, got.Threads[0].Path, got.Threads[0].DiffHunk, got.Threads[0].Comments[0].Body, got.Names["x"]} {
		if strings.ContainsFunc(s, unsafeRune) || !strings.HasPrefix(s, "a\ufffd]52") {
			t.Errorf("escape codes, C1 controls and bidi overrides should be replaced: %q", s)
		}
	}
	if string(got.Raw) != `{"k":1}` {
		t.Errorf("raw JSON should be left for its own decode: %s", got.Raw)
	}
}

func TestStateFileIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permissions")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := filepath.Dir(statePath())
	if err := os.MkdirAll(dir, 0o755); err != nil { // as older versions left it
		t.Fatal(err)
	}
	st, _ := loadState()
	if err := st.save(); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{dir: 0o700, statePath(): 0o600} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: want %o, got %v %v", p, want, fi.Mode().Perm(), err)
		}
	}
}

func TestUpdateFromTheApp(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GOBIN", "/home/me/go/bin")
	for exe, want := range map[string]string{
		"/opt/homebrew/Caskroom/lgtm/0.2.1/lgtm":              "Homebrew",
		"/home/linuxbrew/.linuxbrew/Caskroom/lgtm/0.2.1/lgtm": "Homebrew",
		`C:\Users\me\scoop\apps\lgtm\current\lgtm.exe`:        "Scoop",
		"/home/me/go/bin/lgtm":                                "Go",
		"/usr/bin/lgtm":                                       "",
		"/home/me/Downloads/lgtm_0.2.1_linux_amd64/lgtm":      "",
	} {
		if got := detectUpdater(exe).how; got != want {
			t.Errorf("%s: got %q, want %q", exe, got, want)
		}
	}

	defer func(v string, u func() updater) { version, currentUpdater = v, u }(version, currentUpdater)
	currentUpdater = func() updater { return detectUpdater("/opt/homebrew/Caskroom/lgtm/0.2.1/lgtm") }
	version = "0.2.1"
	m := newModel(time.Minute, "", false)
	m.width, m.latestVersion = 160, "v0.3.0"
	key := func(k string) tea.Cmd {
		nm, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
		m = nm.(model)
		return cmd
	}
	key("U")
	if f := ansi.Strip(m.viewFooter()); !strings.Contains(f, "Update to v0.3.0 with `brew upgrade lgtm`?") {
		t.Fatalf("U should ask first: %q", f)
	}
	key("n")
	if m.confirmUpdate || m.runAfterQuit != nil {
		t.Fatal("any other key should cancel")
	}
	key("U")
	key("y")
	if strings.Join(m.runAfterQuit, " ") != "brew upgrade lgtm" {
		t.Errorf("y should quit and leave the update to main, got %v", m.runAfterQuit)
	}

	currentUpdater = func() updater { return detectUpdater(`C:\Users\me\scoop\apps\lgtm\current\lgtm.exe`) }
	m.runAfterQuit = nil
	key("U")
	if f := ansi.Strip(m.viewFooter()); !strings.Contains(f, "quit (q) and run `scoop update lgtm`") {
		t.Errorf("Scoop should explain how to update: %q", f)
	}
	key("y")
	if m.runAfterQuit != nil {
		t.Error("lgtm can't run Scoop's update itself")
	}

	// A stale daily check: U asks GitHub again instead of saying it's the latest.
	defer func(f func(context.Context) (string, error)) { latestRelease = f }(latestRelease)
	currentUpdater = func() updater { return detectUpdater("/opt/homebrew/Caskroom/lgtm/0.2.1/lgtm") }
	for _, tc := range []struct {
		latest  string
		confirm bool
		status  string
	}{
		{"v0.4.0", true, ""},
		{"v0.2.1", false, "lgtm v0.2.1 is the latest version"},
	} {
		latestRelease = func(context.Context) (string, error) { return tc.latest, nil }
		m.latestVersion, m.versionChecked, m.confirmUpdate = "v0.2.1", time.Now(), false
		cmd := key("U")
		if cmd == nil || m.status != "Checking for updates…" {
			t.Fatalf("U without a known update should check now, status %q", m.status)
		}
		msg := cmd()
		if b, ok := msg.(tea.BatchMsg); ok {
			for _, c := range b {
				if c != nil {
					if vm, ok := c().(versionMsg); ok {
						msg = vm
					}
				}
			}
		}
		nm, _ := m.Update(msg)
		m = nm.(model)
		if m.confirmUpdate != tc.confirm || m.status != tc.status || m.latestVersion != tc.latest {
			t.Errorf("latest %s: confirm=%v status=%q cached=%s", tc.latest, m.confirmUpdate, m.status, m.latestVersion)
		}
	}
}

func TestConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if c, err := loadConfig(path); err != nil || c != defaultConfig() {
		t.Fatalf("no file should mean the defaults: %+v %v", c, err)
	}
	write("notifications: false\ninterval: 2m\n")
	c, err := loadConfig(path)
	want := defaultConfig()
	want.Notifications, want.Interval = false, 2*time.Minute
	if err != nil || c != want {
		t.Errorf("settings left out should keep their defaults: got %+v %v", c, err)
	}
	write("")
	if c, err := loadConfig(path); err != nil || c != defaultConfig() {
		t.Errorf("an empty file should mean the defaults: %+v %v", c, err)
	}
	write("notification: false\n")
	if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "notification") {
		t.Errorf("a misspelled key should be an error, got %v", err)
	}
	write("interval: soon\n")
	if _, err := loadConfig(path); err == nil {
		t.Error("an invalid interval should be an error")
	}
}

func TestNotificationsCanBeTurnedOff(t *testing.T) {
	defer func(on bool, send func(string, string, string, string)) {
		notificationsOn, sendNotification = on, send
	}(notificationsOn, sendNotification)
	sent := 0
	sendNotification = func(string, string, string, string) { sent++ }
	notificationsOn = false
	notifyNew([]PR{{URL: "u", Title: "t"}})
	notifyReplies([]replyNote{{pr: PR{URL: "u"}, comment: comment{Author: "anna", Body: "ok"}}})
	if sent != 0 {
		t.Errorf("nothing should be sent with notifications off, sent %d", sent)
	}
	notificationsOn = true
	notifyNew([]PR{{URL: "u", Title: "t"}})
	if sent != 1 {
		t.Errorf("notifications on should send, sent %d", sent)
	}
}

func TestUnknownThemeListsTheValidOnes(t *testing.T) {
	if err := checkTheme(defaultConfig().Theme); err != nil {
		t.Errorf("the default theme should exist: %v", err)
	}
	if err := checkTheme("drakula"); err == nil || !strings.Contains(err.Error(), "dracula") {
		t.Errorf("a misspelled theme should be an error listing the themes, got %v", err)
	}
}

const imageDiffText = `diff --git a/snaps/old.png b/snaps/login.png
similarity index 80%
rename from snaps/old.png
rename to snaps/login.png
index 16065cdf7a1e..173149106268 100644
Binary files a/snaps/old.png and b/snaps/login.png differ
`

func solidImage(w, h int, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	return img
}

func TestParseDiffFindsChangedImages(t *testing.T) {
	f := parseDiff(imageDiffText)[0]
	if !isImage(f) || f.Path != "snaps/login.png" || f.OldPath != "snaps/old.png" || f.Status != 'R' {
		t.Errorf("got image=%v path=%q old=%q status=%c", isImage(f), f.Path, f.OldPath, f.Status)
	}
	if isImage(parseDiff(sampleDiff)[0]) {
		t.Error("a text diff is not an image")
	}
}

func TestDiffImagesMarksChangedPixels(t *testing.T) {
	white := color.NRGBA{255, 255, 255, 255}
	a, b := solidImage(100, 100, white), solidImage(100, 110, white)
	b.SetNRGBA(42, 17, color.NRGBA{0, 0, 0, 255})
	b.SetNRGBA(10, 10, color.NRGBA{250, 250, 250, 255}) // below the noise threshold
	d := diffImages(a, b)
	if want := 1 + 100*10; d.changed != want {
		t.Errorf("changed %d pixels, want %d (one pixel plus the added rows)", d.changed, want)
	}
	// A single changed pixel must survive heavy downscaling.
	colorProfile = termenv.TrueColor
	lines := blockLines(d.img, d.mask, 10, 5)
	if !strings.Contains(lines[0], ";2;255;0;0m") {
		t.Errorf("the changed pixel's cell should be red: %q", lines[0])
	}
}

func TestFitCellsKeepsAspectRatio(t *testing.T) {
	cell := cellSize{8, 16}
	for _, c := range []struct{ w, h, maxC, maxR, cols, rows int }{
		{1280, 720, 100, 100, 100, 29}, // width-bound
		{1280, 720, 100, 10, 36, 10},   // height-bound
		{80, 32, 100, 100, 10, 2},      // never enlarged past natural size
	} {
		if cols, rows := fitCells(c.w, c.h, c.maxC, c.maxR, cell); cols != c.cols || rows != c.rows {
			t.Errorf("%d×%d in %d×%d: got %d×%d cells, want %d×%d", c.w, c.h, c.maxC, c.maxR, cols, rows, c.cols, c.rows)
		}
	}
}

func TestImageViewWithKittyPlaceholders(t *testing.T) {
	m := newModel(time.Minute, "", false)
	m.width, m.height, m.focus, m.cell = 160, 40, focusDiff, cellSize{8, 16}
	pr := PR{URL: "https://github.com/o/r/pull/1", Number: 1}
	m.prs = []PR{pr}
	m.diffs[pr.URL] = &diffEntry{files: parseDiff(imageDiffText), head: strings.Repeat("a", 40)}
	m.fileCur = 1
	f, key := m.selectedImage()
	if f == nil {
		t.Fatal("the image file should be selected")
	}
	white := color.NRGBA{255, 255, 255, 255}
	m.images[key] = &imagePair{loaded: true,
		before: &imageSide{img: solidImage(400, 200, white)}, after: &imageSide{img: solidImage(400, 240, white)}}
	var sent strings.Builder
	m.kitty = newKitty(&sent)
	m.syncKitty()
	m.kitty.close(io.Discard)

	_, _, diffW := m.columnWidths()
	view := m.viewDiff(diffW, m.bodyHeight())
	if displaySafe(view) != view {
		t.Error("displaySafe must leave placeholder cells alone")
	}
	for i, l := range strings.Split(view, "\n") {
		if w := ansi.StringWidth(l); w != diffW {
			t.Fatalf("line %d is %d wide, want %d", i, w, diffW)
		}
	}
	if n := strings.Count(view, "\U0010EEEE"); n == 0 {
		t.Error("expected placeholder cells")
	}
	if c := strings.Count(sent.String(), "a=t,f=100"); c != 2 {
		t.Errorf("transmitted %d images, want before and after", c)
	}
	if !strings.Contains(sent.String(), "a=p,U=1") {
		t.Error("expected virtual placements")
	}

	m.kitty = nil // closed; the changes view falls back to half blocks
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("v")})
	if m = nm.(model); !m.imageChanges || !strings.Contains(ansi.Strip(m.viewDiff(diffW, m.bodyHeight())), "Changes") {
		t.Error("v should switch to the changes view")
	}
}

func TestKittyTransmitAndReply(t *testing.T) {
	data := bytes.Repeat([]byte{1, 2, 3}, 5000) // several 4096-byte base64 chunks
	out := kittyTransmit(7, data)
	var enc strings.Builder
	parts := strings.Split(strings.TrimSuffix(out, "\x1b\\"), "\x1b\\")
	for i, p := range parts {
		ctrl, payload, _ := strings.Cut(strings.TrimPrefix(p, "\x1b_G"), ";")
		if last := i == len(parts)-1; strings.Contains(ctrl, "m=1") == last {
			t.Errorf("chunk %d: %q", i, ctrl)
		}
		enc.WriteString(payload)
	}
	if got, _ := base64.StdEncoding.DecodeString(enc.String()); !bytes.Equal(got, data) {
		t.Error("chunks don't reassemble to the data")
	}
	if done, ok := kittyReply([]byte("\x1b_Gi=31;OK\x1b\\\x1b[?62;22c")); !done || !ok {
		t.Error("OK then device attributes means supported")
	}
	if done, ok := kittyReply([]byte("\x1b[?1;2c")); !done || ok {
		t.Error("only device attributes means unsupported")
	}
}

func TestImageLoadingWaitsAndStaysBounded(t *testing.T) {
	m := newModel(time.Minute, "", false)
	m.width, m.height, m.focus = 160, 40, focusFiles
	pr := PR{URL: "https://github.com/o/r/pull/1", Number: 1}
	m.prs = []PR{pr}
	m.diffs[pr.URL] = &diffEntry{files: parseDiff(imageDiffText), head: strings.Repeat("a", 40)}
	nm, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	m = nm.(model)
	_, key := m.selectedImage()
	if key == "" || m.images[key] != nil || cmd == nil {
		t.Fatal("selecting an image should wait before loading it")
	}
	nm, _ = m.Update(imageWaitMsg{key})
	if m = nm.(model); m.images[key] == nil {
		t.Fatal("the image should load once it stayed selected")
	}

	// Loaded pictures beyond the memory budget are dropped, oldest first, but
	// never the one on screen.
	old := []string{"old0", "old1", "old2", "old3"}
	for _, k := range old {
		m.images[k] = &imagePair{loaded: true, size: keptImageBytes / 3}
	}
	m.imageOrder = append(old, m.imageOrder...)
	m.applyImages(imageMsg{key: key, pair: &imagePair{loaded: true, size: keptImageBytes / 3,
		err: errors.New("bad \x1b]0;pwned\x07 file")}})
	if m.images[key] == nil || len(m.images) != 3 || m.images["old3"] == nil || m.images["old1"] != nil {
		t.Errorf("kept %v", m.imageOrder)
	}
	if view := m.viewDiff(80, 20); strings.Contains(view, "\x1b]0;") {
		t.Error("error text must be cleaned before it's shown")
	}
}

func TestCommentsPaneWidensWhenFocused(t *testing.T) {
	m := newModel(time.Minute, "", false)
	m.width = 200
	if got := m.commentsWidth(); got != 60 {
		t.Errorf("with the PR list focused the comments get 30%%, got %d", got)
	}
	m.focus = focusComments
	if prW, _, _ := m.columnWidths(); prW != 100 || m.commentsWidth() != 100 {
		t.Errorf("focused comments should split 50/50, got %d | %d", prW, m.commentsWidth())
	}
}

func TestCommentThreadsWrapInsteadOfCutting(t *testing.T) {
	path := "src/Stratsys.Scorecards/Nodes/Service/ReportActions/ReportNode/ReportActionModelBuilder.cs"
	code := "+\tif (action.ShouldBeCommentedWithinNumberOfDaysBeforeDeadline(user) && !action.HasCommentInCurrentPeriod)"
	c := &conversation{Viewer: "me", Threads: []thread{
		{ID: "T1", Path: path, Line: 74, Outdated: true, DiffHunk: "@@ -1 +1 @@\n" + code,
			Comments: []comment{{Author: "anna", Body: "ok"}}},
		{ID: "T2", Path: path, Line: 43, Resolved: true, Comments: []comment{{Author: "anna", Body: "x"}}},
	}}
	const width = 40
	lines, _ := c.render(width, 0, time.Time{}, func(t thread) bool { return t.Resolved })
	var text strings.Builder
	for _, l := range lines {
		if w := ansi.StringWidth(l); w > width {
			t.Errorf("line wider than %d (%d): %q", width, w, ansi.Strip(l))
		}
		s := strings.TrimSpace(ansi.Strip(l))
		s = strings.TrimPrefix(s, "▌")
		text.WriteString(strings.TrimSpace(s))
	}
	if got := wrapCode("+        call(aVeryLongArgumentName, another)", 24); len(got) < 2 || !strings.HasPrefix(got[1], strings.Repeat(" ", 9)) {
		t.Errorf("wrapped code should continue at its indentation, got %q", got)
	}
	got := text.String()
	for _, want := range []string{
		path + ":74·outdated",
		strings.ReplaceAll(strings.ReplaceAll(code, "\t", ""), " ", ""),
		"▸" + path + ":43·✓resolved·1comment",
	} {
		if !strings.Contains(strings.ReplaceAll(got, " ", ""), strings.ReplaceAll(want, " ", "")) {
			t.Errorf("text lost when wrapping, want %q in\n%s", want, got)
		}
	}
}
