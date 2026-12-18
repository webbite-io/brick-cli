package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- A fake brick-api with packages ---

type fakePkgNode struct {
	ID, ParentID, Name, NodeType, PackageKind string
	Deleted                                   bool
}

// fakePackageAPI is just enough of brick-api for the sync engine to meet
// packages: listing (never into a package), node lookups (trash included),
// rename/move, copy, restore, trash, and the package-kind registry. Every
// write is recorded, and an upload of anything fails the test.
type fakePackageAPI struct {
	t     *testing.T
	mu    sync.Mutex
	nodes map[string]*fakePkgNode
	kinds []packageKind
	next  int
	// writes lists every write request, as "METHOD /path body".
	writes []string
	// copyStatus, when set, answers every copy with it.
	copyStatus int
	// allowUploads accepts uploads (counted in uploads) instead of failing
	// the test on one.
	allowUploads bool
	uploads      int
	// quietFeed makes check-updates answer "nothing changed", so passes run
	// incrementally from the cached remote tree.
	quietFeed bool
}

func newFakePackageAPI(t *testing.T) *fakePackageAPI {
	return &fakePackageAPI{t: t, nodes: map[string]*fakePkgNode{"root": {ID: "root", NodeType: "root"}}}
}

func (f *fakePackageAPI) add(n fakePkgNode) {
	f.mu.Lock()
	defer f.mu.Unlock()
	nn := n
	f.nodes[n.ID] = &nn
}

func (f *fakePackageAPI) node(id string) fakePkgNode {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.nodes[id]
}

func (f *fakePackageAPI) takeWrites() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.writes
	f.writes = nil
	return w
}

func (f *fakePackageAPI) pathOf(n *fakePkgNode) string {
	parts := []string{}
	for cur := n; cur != nil && cur.NodeType != "root"; cur = f.nodes[cur.ParentID] {
		parts = append([]string{cur.Name}, parts...)
	}
	return "/" + strings.Join(parts, "/")
}

func (f *fakePackageAPI) resp(n *fakePkgNode) storageNode {
	sn := storageNode{ID: n.ID, ParentID: n.ParentID, Name: n.Name, NodeType: n.NodeType, Path: f.pathOf(n),
		IsDeleted: n.Deleted, PackageKind: n.PackageKind, Etag: `"` + n.ID + `"`}
	if n.PackageKind != "" {
		sn.AppURL = "https://write.example/d/" + n.ID
	}
	return sn
}

func (f *fakePackageAPI) setTrashed(id string, trashed bool) {
	for _, n := range f.nodes {
		if n.ID == id || f.inside(n, id) {
			n.Deleted = trashed
		}
	}
}

func (f *fakePackageAPI) inside(n *fakePkgNode, ancestor string) bool {
	for cur := f.nodes[n.ParentID]; cur != nil; cur = f.nodes[cur.ParentID] {
		if cur.ID == ancestor {
			return true
		}
	}
	return false
}

func (f *fakePackageAPI) nameTaken(parentID, name, except string) bool {
	for _, n := range f.nodes {
		if n.ParentID == parentID && n.Name == name && !n.Deleted && n.ID != except {
			return true
		}
	}
	return false
}

func (f *fakePackageAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/v1/accounts/acct-1")
	var body map[string]string
	if r.Method != "GET" {
		_ = json.NewDecoder(r.Body).Decode(&body)
		b, _ := json.Marshal(body)
		f.writes = append(f.writes, r.Method+" "+p+" "+string(b))
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/package-kinds":
		writeJSON(w, 200, map[string]any{"version": fmt.Sprintf("v%d", len(f.kinds)), "data": f.kinds})
	case p == "/check-updates":
		if !f.quietFeed {
			http.NotFound(w, r) // every pass walks the tree
			return
		}
		writeJSON(w, 200, map[string]any{"data": []storageNode{}, "serverTime": 1000})
	case parts[0] == "files" || parts[0] == "uploads":
		if !f.allowUploads {
			f.t.Errorf("unexpected upload: %s %s", r.Method, p)
			http.Error(w, "no", 400)
			return
		}
		f.uploads++
		f.next++
		writeJSON(w, 201, storageUploadResult{Node: storageNode{ID: fmt.Sprintf("up-%d", f.next), NodeType: "file", Etag: `"up"`}})
	case len(parts) == 3 && parts[2] == "children":
		n := f.nodes[parts[1]]
		if n.PackageKind != "" {
			f.t.Errorf("listed the contents of package %s", n.ID)
		}
		var out []storageNode
		for _, c := range f.nodes {
			if c.ParentID == n.ID && !c.Deleted && c.NodeType != "root" {
				out = append(out, f.resp(c))
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		writeJSON(w, 200, storageNodeList{Data: out, Count: int64(len(out))})
	case len(parts) == 2 && r.Method == "GET":
		n, ok := f.nodes[parts[1]]
		if !ok || (n.Deleted && r.URL.Query().Get("includeTrashed") != "true") {
			http.Error(w, "not found", 404)
			return
		}
		writeJSON(w, 200, f.resp(n))
	case len(parts) == 2 && r.Method == "PATCH":
		n := f.nodes[parts[1]]
		name, parent := n.Name, n.ParentID
		if v, ok := body["name"]; ok {
			name = v
		}
		if v, ok := body["parentId"]; ok {
			parent = v
		}
		if f.nameTaken(parent, name, n.ID) {
			http.Error(w, "conflict", 409)
			return
		}
		n.Name, n.ParentID = name, parent
		writeJSON(w, 200, f.resp(n))
	case len(parts) == 2 && r.Method == "DELETE":
		f.setTrashed(parts[1], true)
		w.WriteHeader(204)
	case len(parts) == 3 && parts[2] == "restore":
		n := f.nodes[parts[1]]
		f.setTrashed(n.ID, false)
		n.ParentID = body["parentId"]
		writeJSON(w, 200, f.resp(n))
	case len(parts) == 3 && parts[2] == "copy":
		if f.copyStatus != 0 {
			http.Error(w, "clone failed", f.copyStatus)
			return
		}
		src := f.nodes[parts[1]]
		if f.nameTaken(body["parentId"], body["name"], "") {
			http.Error(w, "conflict", 409)
			return
		}
		f.next++
		c := &fakePkgNode{ID: fmt.Sprintf("copy-%d", f.next), ParentID: body["parentId"], Name: body["name"], NodeType: src.NodeType, PackageKind: src.PackageKind}
		f.nodes[c.ID] = c
		writeJSON(w, 201, f.resp(c))
	case len(parts) == 1 && parts[0] == "nodes" && r.Method == "POST":
		f.next++
		c := &fakePkgNode{ID: fmt.Sprintf("folder-%d", f.next), ParentID: body["parentId"], Name: body["name"], NodeType: "folder"}
		f.nodes[c.ID] = c
		writeJSON(w, 201, f.resp(c))
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, p)
		http.Error(w, "unexpected", 500)
	}
}

var writeDoc = packageKind{Kind: "writer.doc", App: "Webbite Write", Noun: "document", NounPlural: "documents", PointerExt: ".wdoc"}

type pkgHarness struct {
	t      *testing.T
	api    *fakePackageAPI
	eng    *syncEngine
	folder string
}

func newPkgHarness(t *testing.T, kinds ...packageKind) *pkgHarness {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_ = os.MkdirAll(filepath.Join(home, ".config", "brick"), 0o755)
	api := newFakePackageAPI(t)
	api.kinds = kinds
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	folder := t.TempDir()
	sc := &storageClient{baseURL: server.URL, apiURL: server.URL, accountID: "acct-1", cfg: &Config{AccessToken: "t"}}
	eng := &syncEngine{
		sc: sc, folder: folder, accountID: "acct-1", rootID: "root", conflictMode: "device",
		state:           &SyncState{Folder: folder, Entries: map[string]SyncEntry{}, Folders: map[string]bool{}, FolderIDs: map[string]string{}},
		recentlyWritten: map[string]time.Time{},
		kinds:           &packageKinds{sc: sc},
	}
	return &pkgHarness{t: t, api: api, eng: eng, folder: folder}
}

func (h *pkgHarness) pass() {
	h.t.Helper()
	// A full walk of both sides, as there is no watcher here to report
	// local changes.
	if err := h.eng.reconcileAllImpl(context.Background(), true, nil); err != nil {
		h.t.Fatalf("reconcileAll: %v", err)
	}
}

func (h *pkgHarness) abs(rel string) string { return filepath.Join(h.folder, filepath.FromSlash(rel)) }

func (h *pkgHarness) read(rel string) *packagePointer {
	h.t.Helper()
	p, ok := readPointerFile(h.abs(rel))
	if !ok {
		h.t.Fatalf("%s is not a pointer file", rel)
	}
	return p
}

func (h *pkgHarness) exists(rel string) bool {
	_, err := os.Stat(h.abs(rel))
	return err == nil
}

func (h *pkgHarness) wantWrites(want ...string) {
	h.t.Helper()
	got := h.api.takeWrites()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		h.t.Fatalf("writes to Brick:\n  got  %q\n  want %q", got, want)
	}
}

// --- Pointer format ---

func TestPointerFormat(t *testing.T) {
	b := encodePointer("writer.doc", "acct", "node", "https://w.example/d/node?a=1&b=2")
	want := `{"type":"webbite.package","kind":"writer.doc","v":1,"accountId":"acct","nodeId":"node","url":"https://w.example/d/node?a=1&b=2"}` + "\n"
	if string(b) != want {
		t.Fatalf("encodePointer:\n got %s\nwant %s", b, want)
	}
	p, ok := parsePointer(append([]byte("\xef\xbb\xbf  "), b...))
	if !ok || p.NodeID != "node" || p.Kind != "writer.doc" {
		t.Fatalf("parsePointer = %+v, %v", p, ok)
	}
	for _, bad := range []string{"", "[]", `{"type":"other"}`, "not json", `{"type":"webbite.package"` + strings.Repeat(" ", pointerMaxBytes) + "}"} {
		if _, ok := parsePointer([]byte(bad)); ok {
			t.Errorf("parsePointer(%.30q) = ok, want not a pointer", bad)
		}
	}
	// Unknown fields from a later format are ignored.
	if _, ok := parsePointer([]byte(`{"type":"webbite.package","v":2,"nodeId":"x","extra":true}`)); !ok {
		t.Error("a pointer with an unknown field was not recognised")
	}
}

func TestPointerNames(t *testing.T) {
	if got := pointerName("Report", ".wdoc", 1); got != "Report.wdoc" {
		t.Errorf("pointerName 1 = %q", got)
	}
	if got := pointerName("a/b", ".wdoc", 2); got != "a_b (2).wdoc" {
		t.Errorf("pointerName 2 = %q", got)
	}
	for name, want := range map[string]bool{"Report.wdoc": true, "Report (2).wdoc": true, "Report (1).wdoc": false, "Report (02).wdoc": false, "Report (x).wdoc": false, "Other.wdoc": false, "Report.webbite": false} {
		if got := isPointerNameFor(name, "Report", ".wdoc"); got != want {
			t.Errorf("isPointerNameFor(%q) = %v, want %v", name, got, want)
		}
	}
	var kinds *packageKinds // knows no kinds
	if got := kinds.titleFromPointerName("Plan.WEBBITE", "x.y"); got != "Plan" {
		t.Errorf("titleFromPointerName = %q, want Plan", got)
	}
	if got := kinds.ext("x.y"); got != fallbackPointerExt {
		t.Errorf("ext of an unknown kind = %q", got)
	}
}

// --- Remote -> local ---

func TestPackageSyncsAsPointer(t *testing.T) {
	h := newPkgHarness(t, writeDoc)
	h.api.add(fakePkgNode{ID: "docs", ParentID: "root", Name: "Docs", NodeType: "folder"})
	h.api.add(fakePkgNode{ID: "pkg", ParentID: "docs", Name: "Report", NodeType: "folder", PackageKind: "writer.doc"})
	h.api.add(fakePkgNode{ID: "asset", ParentID: "pkg", Name: "image.png", NodeType: "file"})
	h.pass()

	p := h.read("Docs/Report.wdoc")
	if p.NodeID != "pkg" || p.AccountID != "acct-1" || p.URL != "https://write.example/d/pkg" {
		t.Fatalf("pointer = %+v", p)
	}
	if h.exists("Docs/Report") {
		t.Fatal("the package was synced as a folder")
	}
	if en := h.eng.state.Entries["Docs/Report.wdoc"]; en.NodeID != "pkg" || en.PackageKind != "writer.doc" {
		t.Fatalf("entry = %+v", en)
	}
	h.pass()
	h.wantWrites()

	// Renamed in Brick: the pointer follows. Trashed: it goes. Restored: back.
	h.api.mu.Lock()
	h.api.nodes["pkg"].Name = "Final"
	h.api.mu.Unlock()
	h.pass()
	if h.exists("Docs/Report.wdoc") || h.read("Docs/Final.wdoc").NodeID != "pkg" {
		t.Fatal("rename in Brick wasn't mirrored")
	}
	h.api.mu.Lock()
	h.api.setTrashed("pkg", true)
	h.api.mu.Unlock()
	h.pass()
	if h.exists("Docs/Final.wdoc") {
		t.Fatal("pointer to a trashed package was kept")
	}
	h.api.mu.Lock()
	h.api.setTrashed("pkg", false)
	h.api.mu.Unlock()
	h.pass()
	h.read("Docs/Final.wdoc")
	h.wantWrites()
}

func TestSameTitlesGetStableNames(t *testing.T) {
	h := newPkgHarness(t, writeDoc)
	h.api.add(fakePkgNode{ID: "b", ParentID: "root", Name: "Notes", NodeType: "folder", PackageKind: "writer.doc"})
	h.api.add(fakePkgNode{ID: "c", ParentID: "root", Name: "Notes", NodeType: "folder", PackageKind: "writer.doc"})
	h.pass()
	if h.read("Notes.wdoc").NodeID != "b" || h.read("Notes (2).wdoc").NodeID != "c" {
		t.Fatal("same-title packages not named Notes.wdoc and Notes (2).wdoc")
	}
	// A newcomer sorting first never takes a name already given.
	h.api.add(fakePkgNode{ID: "a", ParentID: "root", Name: "Notes", NodeType: "folder", PackageKind: "writer.doc"})
	h.pass()
	h.pass()
	if h.read("Notes.wdoc").NodeID != "b" || h.read("Notes (2).wdoc").NodeID != "c" || h.read("Notes (3).wdoc").NodeID != "a" {
		t.Fatal("names changed when a third package with the same title appeared")
	}
	h.wantWrites()
}

// --- Local -> remote ---

func TestLocalPointerRenameAndMove(t *testing.T) {
	h := newPkgHarness(t, writeDoc)
	h.api.add(fakePkgNode{ID: "other", ParentID: "root", Name: "Other", NodeType: "folder"})
	h.api.add(fakePkgNode{ID: "pkg", ParentID: "root", Name: "A", NodeType: "folder", PackageKind: "writer.doc"})
	h.pass()

	if err := os.Rename(h.abs("A.wdoc"), h.abs("B.wdoc")); err != nil {
		t.Fatal(err)
	}
	h.pass()
	h.wantWrites(`PATCH /nodes/pkg {"name":"B"}`)
	if n := h.api.node("pkg"); n.Name != "B" || n.Deleted {
		t.Fatalf("package after rename: %+v", n)
	}

	if err := os.Rename(h.abs("B.wdoc"), h.abs("Other/B.wdoc")); err != nil {
		t.Fatal(err)
	}
	h.pass()
	h.wantWrites(`PATCH /nodes/pkg {"parentId":"other"}`)
	if n := h.api.node("pkg"); n.ParentID != "other" || n.Deleted {
		t.Fatalf("package after move: %+v", n)
	}

	// Into a new local folder, along with it: the folder is created, the
	// package moved, nothing trashed.
	if err := os.MkdirAll(h.abs("New"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(h.abs("Other"), h.abs("New/Other")); err != nil {
		t.Fatal(err)
	}
	h.pass()
	if n := h.api.node("pkg"); n.Deleted || h.api.node(n.ParentID).Name != "Other" || h.api.node(h.api.node(n.ParentID).ParentID).Name != "New" {
		t.Fatalf("package after its folder moved locally: %+v", n)
	}
	h.read("New/Other/B.wdoc")
	// The package is moved out of the old folder before that is trashed.
	h.wantWrites(`POST /nodes {"name":"New","parentId":"root"}`, `POST /nodes {"name":"Other","parentId":"folder-1"}`,
		`PATCH /nodes/pkg {"parentId":"folder-2"}`, `DELETE /nodes/other null`)
	h.pass()
	for _, w := range h.api.takeWrites() {
		t.Errorf("a settled pass wrote %s", w)
	}

	// An extension-only rename changes nothing in Brick, and is put back.
	if err := os.Rename(h.abs("New/Other/B.wdoc"), h.abs("New/Other/B.webbite")); err != nil {
		t.Fatal(err)
	}
	h.pass()
	h.wantWrites()
	if !h.exists("New/Other/B.wdoc") || h.exists("New/Other/B.webbite") {
		t.Fatal("extension-only rename wasn't put back")
	}
}

func TestLocalPointerCopyDeleteAndRestore(t *testing.T) {
	h := newPkgHarness(t, writeDoc)
	h.api.add(fakePkgNode{ID: "pkg", ParentID: "root", Name: "Plan", NodeType: "folder", PackageKind: "writer.doc"})
	h.pass()

	data, _ := os.ReadFile(h.abs("Plan.wdoc"))
	if err := os.WriteFile(h.abs("Plan copy.wdoc"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	h.pass()
	h.wantWrites(`POST /nodes/pkg/copy {"name":"Plan copy","parentId":"root"}`)
	if p := h.read("Plan copy.wdoc"); p.NodeID != "copy-1" {
		t.Fatalf("copied pointer names %s, want the copy", p.NodeID)
	}
	if h.read("Plan.wdoc").NodeID != "pkg" {
		t.Fatal("the original pointer changed")
	}

	// Deleted: trashed, restorably.
	saved, _ := os.ReadFile(h.abs("Plan.wdoc"))
	if err := os.Remove(h.abs("Plan.wdoc")); err != nil {
		t.Fatal(err)
	}
	h.pass()
	h.wantWrites(`DELETE /nodes/pkg null`)

	// Moved back in later (it was moved out of the sync folder): restored.
	if err := os.WriteFile(h.abs("Back.wdoc"), saved, 0o644); err != nil {
		t.Fatal(err)
	}
	h.pass()
	h.wantWrites(`POST /nodes/pkg/restore {"parentId":"root"}`, `PATCH /nodes/pkg {"name":"Back"}`)
	if n := h.api.node("pkg"); n.Deleted || n.Name != "Back" {
		t.Fatalf("package after restore: %+v", n)
	}
}

func TestCopyCloneFailureDropsThePointer(t *testing.T) {
	h := newPkgHarness(t, writeDoc)
	h.api.add(fakePkgNode{ID: "pkg", ParentID: "root", Name: "Plan", NodeType: "folder", PackageKind: "writer.doc"})
	h.pass()
	h.api.copyStatus = http.StatusBadGateway
	data, _ := os.ReadFile(h.abs("Plan.wdoc"))
	_ = os.WriteFile(h.abs("Dup.wdoc"), data, 0o644)
	h.pass()
	if h.exists("Dup.wdoc") {
		t.Fatal("pointer of a failed copy was kept")
	}
	h.api.takeWrites()
	h.pass()
	h.wantWrites()
}

func TestForeignAndEditedPointers(t *testing.T) {
	h := newPkgHarness(t, writeDoc)
	h.api.add(fakePkgNode{ID: "pkg", ParentID: "root", Name: "Mine", NodeType: "folder", PackageKind: "writer.doc"})
	h.pass()

	// Another account's pointer, and one to a package that is gone: nothing
	// is uploaded (the fake fails the test on any upload) or changed.
	_ = os.WriteFile(h.abs("Theirs.wdoc"), encodePointer("writer.doc", "acct-2", "x", "https://w/x"), 0o644)
	_ = os.WriteFile(h.abs("Gone.wdoc"), encodePointer("writer.doc", "acct-1", "purged", "https://w/p"), 0o644)
	// Edited: written back.
	_ = os.WriteFile(h.abs("Mine.wdoc"), []byte(`{"type":"webbite.package","nodeId":"pkg","note":"hi"}`), 0o644)
	h.pass()
	h.pass()
	h.wantWrites()
	if !h.exists("Theirs.wdoc") || !h.exists("Gone.wdoc") {
		t.Fatal("a rejected pointer was removed")
	}
	data, _ := os.ReadFile(h.abs("Mine.wdoc"))
	if string(data) != h.eng.remoteTreeFiles["Mine.wdoc"].pointer {
		t.Fatalf("edited pointer not rewritten: %s", data)
	}
}

// --- Migrating a folder an older client synced ---

func TestMigratePackageFolders(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%v", changed), func(t *testing.T) {
			h := newPkgHarness(t, writeDoc)
			h.api.add(fakePkgNode{ID: "pkg", ParentID: "root", Name: "Report", NodeType: "folder", PackageKind: "writer.doc"})
			_ = os.MkdirAll(h.abs("Report"), 0o755)
			_ = os.WriteFile(h.abs("Report/img.png"), []byte("image"), 0o644)
			hash, _ := hashFile(h.abs("Report/img.png"))
			h.eng.state.Folders["Report"] = true
			h.eng.state.FolderIDs["Report"] = "pkg"
			h.eng.state.Entries["Report/img.png"] = SyncEntry{RelPath: "Report/img.png", NodeID: "asset", RemoteEtag: `"asset"`, LocalHash: hash}
			if changed {
				_ = os.WriteFile(h.abs("Report/mine.txt"), []byte("local"), 0o644)
				h.api.allowUploads = true // the kept old copy syncs as an ordinary folder
			}
			h.pass()
			h.read("Report.wdoc")
			if h.exists("Report") {
				t.Fatal("the old folder is still there")
			}
			if got := h.exists("Report (old copy)/mine.txt"); got != changed {
				t.Fatalf("old copy kept = %v, want %v", got, changed)
			}
			for _, w := range h.api.takeWrites() {
				// Only the kept old copy may be pushed, as a new folder and its files.
				if !changed || !(strings.HasPrefix(w, "POST /nodes ") || strings.HasPrefix(w, "POST /files")) {
					t.Errorf("migration wrote to Brick: %s", w)
				}
			}
			if _, tracked := h.eng.state.Entries["Report/img.png"]; tracked {
				t.Error("the asset's state entry survived")
			}
		})
	}
}

// --- Kinds the client doesn't know ---

func TestUnknownKindUsesFallbackThenRenamesLocally(t *testing.T) {
	h := newPkgHarness(t, writeDoc)
	h.api.add(fakePkgNode{ID: "s", ParentID: "root", Name: "Budget", NodeType: "folder", PackageKind: "test.sheet"})
	h.pass()
	if h.read("Budget.webbite").Kind != "test.sheet" {
		t.Fatal("unknown kind not synced with the fallback extension")
	}

	// Moved locally like any package, by content alone.
	_ = os.MkdirAll(h.abs("Sheets"), 0o755)
	if err := os.Rename(h.abs("Budget.webbite"), h.abs("Sheets/Budget.webbite")); err != nil {
		t.Fatal(err)
	}
	h.pass()
	if n := h.api.node("s"); n.Deleted || h.api.node(n.ParentID).Name != "Sheets" {
		t.Fatalf("unknown-kind package after a local move: %+v", n)
	}
	h.api.takeWrites()

	// Its registry entry arrives: renamed locally, nothing sent to Brick.
	h.api.mu.Lock()
	h.api.kinds = append(h.api.kinds, packageKind{Kind: "test.sheet", Noun: "sheet", PointerExt: ".wsheet"})
	h.api.mu.Unlock()
	h.eng.kinds.mu.Lock()
	h.eng.kinds.cache.FetchedAt = time.Now().Add(-2 * time.Hour)
	h.eng.kinds.lastAttempt = time.Now().Add(-2 * time.Hour)
	h.eng.kinds.mu.Unlock()
	h.pass()
	h.pass()
	h.wantWrites()
	if h.exists("Sheets/Budget.webbite") || h.read("Sheets/Budget.wsheet").NodeID != "s" {
		t.Fatal("pointer not renamed to the kind's extension")
	}
}

// --- Remote delta ---

func TestRemoteDeltaMapsPackageToPointer(t *testing.T) {
	e := &syncEngine{accountID: "acct-1",
		remoteTreeFiles: map[string]storageNode{}, remoteTreeFolders: map[string]storageNode{"Docs": {ID: "docs"}},
		remoteTreeFolderID: map[string]string{"Docs": "docs"}, remoteTreeIDToRel: map[string]string{"docs": "Docs"}}
	pkg := storageNode{ID: "pkg", Name: "Report", NodeType: "folder", PackageKind: "writer.doc", Path: "/Docs/Report"}
	got := e.applyRemoteDelta([]storageNode{pkg})
	if _, ok := e.remoteTreeFiles["Docs/Report.webbite"]; !ok || len(got) != 1 || got[0] != "Docs/Report.webbite" {
		t.Fatalf("delta: files=%v affected=%v", e.remoteTreeFiles, got)
	}
	if _, isFolder := e.remoteTreeFolders["Docs/Report"]; isFolder {
		t.Fatal("package cached as a folder")
	}
	pkg.Path, pkg.Name = "/Report 2", "Report 2"
	got = e.applyRemoteDelta([]storageNode{pkg})
	if _, ok := e.remoteTreeFiles["Report 2.webbite"]; !ok || len(e.remoteTreeFiles) != 1 {
		t.Fatalf("moved package: files=%v affected=%v", e.remoteTreeFiles, got)
	}
	pkg.IsDeleted = true
	got = e.applyRemoteDelta([]storageNode{pkg})
	if len(e.remoteTreeFiles) != 0 || len(got) != 1 || got[0] != "Report 2.webbite" {
		t.Fatalf("trashed package: files=%v affected=%v", e.remoteTreeFiles, got)
	}
}

// TestIncrementalPassMovesRatherThanTrashes is a watcher-driven pass: only the
// two paths of a rename are reported, and the remote tree comes from cache.
// The vanished pointer must be matched to the new one, never trashed.
func TestIncrementalPassMovesRatherThanTrashes(t *testing.T) {
	h := newPkgHarness(t, writeDoc)
	h.api.add(fakePkgNode{ID: "pkg", ParentID: "root", Name: "A", NodeType: "folder", PackageKind: "writer.doc"})
	h.api.quietFeed = true
	ctx := context.Background()
	if err := h.eng.reconcileAll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.eng.reconcileAll(ctx); err != nil { // converged, cache in place
		t.Fatal(err)
	}
	h.wantWrites()

	if err := os.Rename(h.abs("A.wdoc"), h.abs("B.wdoc")); err != nil {
		t.Fatal(err)
	}
	if err := h.eng.reconcileLocalChanges(ctx, []string{"A.wdoc", "B.wdoc"}); err != nil {
		t.Fatal(err)
	}
	h.wantWrites(`PATCH /nodes/pkg {"name":"B"}`)
	if en := h.eng.state.Entries["B.wdoc"]; en.NodeID != "pkg" || en.PackageKind == "" {
		t.Fatalf("entry at the new name = %+v", en)
	}

	if err := os.Remove(h.abs("B.wdoc")); err != nil {
		t.Fatal(err)
	}
	if err := h.eng.reconcileLocalChanges(ctx, []string{"B.wdoc"}); err != nil {
		t.Fatal(err)
	}
	h.wantWrites(`DELETE /nodes/pkg null`)
}
