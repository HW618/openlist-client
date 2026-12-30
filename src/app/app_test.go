package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"

	"github.com/HW618/openlist-client/src/internal/browse"
	"github.com/HW618/openlist-client/src/internal/openlist"
	"github.com/HW618/openlist-client/src/internal/store"
)

func TestMain(m *testing.M) {
	startupChecks = false
	nsgotest.Main(m)
}

// fakeServer is an OpenList server with a tree of folders in memory.
type fakeServer struct {
	*httptest.Server
	mu            sync.Mutex
	tree          map[string][]fakeEntry
	logs          []string
	taskReads     int              // GETs of the admin-only task list
	offlineUndone []map[string]any // admin unfinished offline tasks; defaults when nil
	offlineDone   []map[string]any // admin finished offline tasks; defaults when nil
	loginDelay    time.Duration    // slows sign-ins down, so requests can pile up
	listDelay     time.Duration    // slows folder reads, so startup can be timed
	failList      bool             // makes folder reads fail, for refresh errors
}

type fakeEntry struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	IsDir bool   `json:"is_dir"`
	Mod   string `json:"modified"`
	Type  int    `json:"type"`
}

func newFakeServer(t *testing.T) *fakeServer {
	f := &fakeServer{tree: map[string][]fakeEntry{
		"/":             {{Name: "Docs", IsDir: true}, {Name: "Media", IsDir: true}},
		"/Docs":         {{Name: "notes.txt", Size: 12}, {Name: "Reports", IsDir: true}},
		"/Docs/Reports": {},
		"/Media":        {{Name: "movie.mp4", Size: 5 << 20, Type: 2}},
	}}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success", "data": data})
	}
	mux.HandleFunc("/api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Username, Password string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.logs = append(f.logs, "login "+req.Username)
		delay := f.loginDelay
		f.mu.Unlock()
		time.Sleep(delay)
		if req.Username == "alice" && req.Password == "secret" {
			reply(w, map[string]any{"token": "good"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 400, "message": "wrong username or password"})
	})
	mux.HandleFunc("/api/fs/list", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Path string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		delay := f.listDelay
		fail := f.failList
		f.mu.Unlock()
		time.Sleep(delay)
		if fail {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 500, "message": "disk is offline"})
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		items := f.tree[req.Path]
		for i := range items {
			items[i].Mod = "2026-01-02T03:04:05Z"
		}
		reply(w, map[string]any{"content": items, "total": len(items), "provider": "Local"})
	})
	mux.HandleFunc("/api/fs/mkdir", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Path string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		dir, name := path.Split(req.Path)
		dir = path.Clean(dir)
		f.tree[dir] = append(f.tree[dir], fakeEntry{Name: name, IsDir: true})
		f.tree[req.Path] = nil
		f.logs = append(f.logs, "mkdir "+req.Path)
		reply(w, nil)
	})
	mux.HandleFunc("/api/fs/remove", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Dir   string
			Names []string
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tree[req.Dir] = slices.DeleteFunc(f.tree[req.Dir], func(e fakeEntry) bool { return slices.Contains(req.Names, e.Name) })
		for _, n := range req.Names {
			f.logs = append(f.logs, "remove "+path.Join(req.Dir, n))
		}
		reply(w, nil)
	})
	mux.HandleFunc("/api/fs/move", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SrcDir string `json:"src_dir"`
			DstDir string `json:"dst_dir"`
			Names  []string
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, n := range req.Names {
			for _, e := range f.tree[req.SrcDir] {
				if e.Name == n {
					f.tree[req.DstDir] = append(f.tree[req.DstDir], e)
				}
			}
			f.logs = append(f.logs, "move "+path.Join(req.SrcDir, n)+" "+req.DstDir)
		}
		f.tree[req.SrcDir] = slices.DeleteFunc(f.tree[req.SrcDir], func(e fakeEntry) bool { return slices.Contains(req.Names, e.Name) })
		reply(w, nil)
	})
	mux.HandleFunc("/api/public/offline_download_tools", func(w http.ResponseWriter, r *http.Request) {
		reply(w, []string{"aria2", "qBittorrent"})
	})
	mux.HandleFunc("/api/fs/add_offline_download", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Path string
			URLs []string `json:"urls"`
			Tool string
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.logs = append(f.logs, "offline "+req.Tool+" "+req.Path+" "+req.URLs[0])
		reply(w, map[string]any{"tasks": []any{}})
	})
	mux.HandleFunc("/api/admin/task/", func(w http.ResponseWriter, r *http.Request) {
		// alice is no admin, as on a real server: the task list is refused
		// with 403, not with an expired token. The other tokens stand for
		// admins, so the offline tests keep their tasks.
		f.mu.Lock()
		if r.Method == http.MethodGet {
			f.taskReads++
		}
		f.mu.Unlock()
		switch r.Header.Get("Authorization") {
		case "good", "demoted":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 403, "message": "You are not an admin"})
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		var data any = []any{}
		switch r.URL.Path {
		case "/api/admin/task/offline_download/undone":
			if f.offlineUndone != nil {
				data = f.offlineUndone
			} else {
				data = []map[string]any{{"id": "a", "name": "download a.iso to (/Media)", "state": 1, "status": "[aria2]: downloading", "progress": 42.5}}
			}
		case "/api/admin/task/offline_download/done":
			if f.offlineDone != nil {
				data = f.offlineDone
			} else {
				data = []map[string]any{{"id": "b", "name": "download b.iso to (/Media)", "state": 7, "error": "disk is full", "progress": 10},
					{"id": "c", "name": "download c.iso to (/Media)", "state": 2, "progress": 100}}
			}
		}
		if r.Method == http.MethodPost {
			f.logs = append(f.logs, "task "+path.Base(r.URL.Path)+" "+r.URL.Query().Get("tid"))
		}
		reply(w, data)
	})
	mux.HandleFunc("/api/me", func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "good":
			reply(w, map[string]any{"id": 3, "username": "alice", "role": 0})
		case "admin":
			reply(w, map[string]any{"id": 1, "username": "admin", "role": 2})
		case "demoted":
			// Says admin, though the admin-only task list refuses it: the
			// role can change on the server between the two calls.
			reply(w, map[string]any{"id": 5, "username": "alice", "role": 2})
		case "off":
			reply(w, map[string]any{"id": 4, "username": "bob", "role": 0, "disabled": true})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "guest user is disabled, login please"})
		}
	})
	mux.HandleFunc("/api/fs/get", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Path string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply(w, map[string]any{"name": path.Base(req.Path), "size": 12, "is_dir": false, "raw_url": "http://" + r.Host + "/d" + req.Path, "type": 4})
	})
	mux.HandleFunc("/d/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello, world"))
	})
	f.Server = httptest.NewServer(cors(mux))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeServer) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.logs)
}

// adminTaskReads is how many times the admin-only task list was asked for.
func (f *fakeServer) adminTaskReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.taskReads
}

// seed is saved state with one site on the server.
func seed(url string) nsgotest.Option { return seedIn(url, "") }

// seedIn is seed with downloads saved in localDir.
func seedIn(url, localDir string) nsgotest.Option {
	sites, _ := json.Marshal(map[string]any{"version": 1, "value": []store.Site{{ID: "s1", Name: "Home", URL: url, Settings: store.SiteSettings{LocalDir: localDir}}}})
	return nsgotest.Storage(map[string]string{"sites": string(sites), "currentSite": `{"version":1,"value":"s1"}`})
}

// seedCachedRoot is seed with the last root listing already on disk.
func seedCachedRoot(url string) nsgotest.Option {
	sites, _ := json.Marshal(map[string]any{"version": 1, "value": []store.Site{{ID: "s1", Name: "Home", URL: url}}})
	cache, _ := json.Marshal(map[string]any{"version": 1, "value": map[string]any{
		"Order": []string{url + "|/"},
		"Folders": map[string]any{url + "|/": map[string]any{
			"Dir": "/", "Provider": "Local",
			"Items": []map[string]any{
				{"Name": "Docs", "Path": "/Docs", "IsDir": true},
				{"Name": "Media", "Path": "/Media", "IsDir": true},
			},
		}},
	}})
	return nsgotest.Storage(map[string]string{"sites": string(sites), "currentSite": `{"version":1,"value":"s1"}`, "dirCache": string(cache)})
}

func start(t *testing.T, opts ...nsgotest.Option) *nsgotest.App {
	return startWith(t, &store.MemorySecrets{}, opts...)
}

// startWith is start with the tokens already kept.
func startWith(t *testing.T, secrets store.Secrets, opts ...nsgotest.Option) *nsgotest.App {
	prevGuide := notifyGuide
	notifyGuide = false
	t.Cleanup(func() { notifyGuide = prevGuide })
	return nsgotest.Start(t, func(cx *core.Scope) core.Node { return rootWith(cx, secrets) }, opts...)
}

// startWithApp is startWith that also hands back the app's state, for what
// runs off the screen.
func startWithApp(t *testing.T, secrets store.Secrets, opts ...nsgotest.Option) (*nsgotest.App, *App) {
	prevGuide := notifyGuide
	notifyGuide = false
	t.Cleanup(func() { notifyGuide = prevGuide })
	var state *App
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		node, a := buildRoot(cx, secrets)
		state = a
		return node
	}, opts...)
	return app, state
}

// readOnlyDir is a folder nothing can be written in.
func readOnlyDir(t *testing.T) string {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	return dir
}

func TestFirstRunAsksForASite(t *testing.T) {
	app := start(t)
	app.WaitFor("text:Connect your first OpenList server", time.Second)
	app.Press("id:add-site")
	app.WaitFor("id:site-name", time.Second)
}

func TestAddSiteThenBrowse(t *testing.T) {
	srv := newFakeServer(t)
	secrets := &store.MemorySecrets{}
	app := startWith(t, secrets)
	app.Press("id:add-site")
	app.Type("id:site-name", "Studio")
	app.Type("id:site-url", srv.URL)
	app.Type("id:site-user", "alice")
	app.Type("id:site-pass", "secret")
	app.Press("id:site-save")
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.WaitFor("id:site-pill >> text:Studio", time.Second)
	if !slices.Contains(srv.log(), "login alice") {
		t.Fatal("the site was not signed in to when it was added")
	}
	app.WaitUntil(2*time.Second, func() bool {
		for _, s := range savedSites(t, app) {
			if s.Name != "Studio" {
				continue
			}
			tok, ok := secrets.Get(s.ID)
			if !ok || tok != "good" {
				return false
			}
			acct, ok := secrets.Login(s.ID)
			return ok && acct.User == "alice" && acct.Pass == "secret"
		}
		return false
	})
}

// savedSites reads the sites the app keeps.
func savedSites(t *testing.T, app *nsgotest.App) []store.Site {
	t.Helper()
	raw, ok := app.Storage().GetItem("sites")
	if !ok {
		t.Fatal("no sites are saved")
	}
	var v struct {
		Value []store.Site `json:"value"`
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	return v.Value
}

func TestBrowsesIntoFoldersAndBack(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:file-Docs")
	app.WaitFor("id:file-notes.txt", 2*time.Second)
	if app.Exists("id:file-Media") {
		t.Fatal("Media is not in Docs")
	}
	app.Press("text:Root")
	app.WaitFor("id:file-Media", 2*time.Second)
}

func TestSearchFiltersTheFolder(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Type("id:search", "med")
	app.WaitFor("id:file-Media", 3*time.Second)
	if app.Exists("id:file-Docs") {
		t.Fatal("Docs should be filtered out")
	}
	app.Type("id:search", "zzz")
	app.Advance(time.Second) // typing paused: the search below the folder starts
	app.WaitFor("text:No matching files", 5*time.Second)
}

// The folder search reaches the folders below it, though the server has no
// search index (the fake server answers its search with an error).
func TestSearchLooksBelowTheFolder(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Type("id:search", "movie")
	app.Advance(time.Second)
	app.WaitFor("id:file-movie.mp4", 5*time.Second)
	if app.Exists("id:file-Docs") {
		t.Fatal("Docs does not match")
	}
}

// A new search never shows what an earlier one found.
func TestNewSearchDropsTheEarlierResults(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("text:Everywhere")
	app.Type("id:search", "movie")
	app.Advance(time.Second)
	app.WaitFor("id:file-movie.mp4", 5*time.Second)
	app.Type("id:search", "x") // "moviex": the earlier hit is gone at once
	if app.Exists("id:file-movie.mp4") {
		t.Fatal("the earlier results are still shown")
	}
	app.Advance(time.Second)
	app.WaitFor("text:No matching files", 5*time.Second)
}

func TestGlobalSearchLooksThroughTheServer(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:file-Docs")
	app.WaitFor("id:file-notes.txt", 2*time.Second)
	app.Press("text:Everywhere")
	app.Type("id:search", "movie")
	app.Advance(time.Second)
	app.WaitFor("id:file-movie.mp4", 5*time.Second)
}

func TestLongPressSelectsAndDeletes(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:file-Docs")
	app.WaitFor("id:file-notes.txt", 2*time.Second)
	app.LongPress("id:file-notes.txt")
	app.WaitFor("text:1 selected", time.Second)
	app.Press("id:file-Reports")
	app.WaitFor("text:2 selected", time.Second)
	app.Press("text:Delete")
	app.Press("role:button Delete >> nth=1")
	app.WaitUntil(2*time.Second, func() bool { return len(srv.log()) == 2 })
	app.WaitForGone("id:file-notes.txt", 2*time.Second)
}

func TestStorageRootsCannotBeDeleted(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.LongPress("id:file-Docs")
	app.Press("text:Delete")
	app.Press("role:button Delete >> nth=1")
	app.WaitFor("text:Storage roots can't be deleted", time.Second)
	if got := srv.log(); len(got) != 0 {
		t.Fatalf("server log: %v", got)
	}
}

func TestFloatingMenuCreatesAFolder(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:fab")
	app.WaitFor("id:fab-menu", time.Second)
	app.Press("role:button New folder")
	app.Type("id:mkdir-input", "Archive")
	app.Press("id:mkdir-confirm")
	app.WaitFor("id:file-Archive", 2*time.Second)
	if got := srv.log(); len(got) != 1 || got[0] != "mkdir /Archive" {
		t.Fatalf("server log: %v", got)
	}
}

func TestViewToggleShowsGrid(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-list", 2*time.Second)
	app.Press("id:view-toggle")
	app.WaitFor("id:file-Docs", time.Second)
	if app.Exists("id:file-list") {
		t.Fatal("the list should be gone in grid view")
	}
}

func TestTabsAndSettings(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.Press("id:tab-transfers")
	app.WaitFor("id:filter-all", time.Second)
	app.Press("id:tab-settings")
	app.WaitFor("text:Saved OpenList sites", time.Second)
	app.WaitFor("text:Home", time.Second)
	app.Press("id:dark-switch")
	app.WaitFor("text:Dark mode", time.Second)
}

func TestSettingsShowsOnlyTheConnectedSiteUntilExpanded(t *testing.T) {
	srv := newFakeServer(t)
	sites, _ := json.Marshal(map[string]any{"version": 1, "value": []store.Site{
		{ID: "s0", Name: "Office", URL: srv.URL},
		{ID: "s1", Name: "Home", URL: srv.URL},
		{ID: "s2", Name: "Lab", URL: srv.URL}}})
	app := start(t, nsgotest.Storage(map[string]string{"sites": string(sites), "currentSite": `{"version":1,"value":"s1"}`}))
	app.Press("id:tab-settings")
	app.WaitFor("id:sites-toggle", time.Second)
	if app.Exists("text:Office") || app.Exists("text:Lab") {
		t.Fatal("only the connected site should show before expanding")
	}
	app.Press("id:sites-toggle")
	app.WaitFor("text:Office", time.Second)
	app.WaitFor("text:Lab", time.Second)
	app.Press("id:sites-toggle")
	app.WaitFor("text:Home", time.Second)
	if app.Exists("text:Office") {
		t.Fatal("collapsing should hide the other sites")
	}
}

func TestSettingsListsDefaultFolders(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.Press("id:tab-settings")
	app.WaitFor("text:Offline download folder", time.Second)
	app.WaitFor("text:Files page folder", time.Second)
	app.WaitFor("text:Download folder on this device", time.Second)
}

func TestPreviewOfUnsupportedFile(t *testing.T) {
	srv := newFakeServer(t)
	srv.tree["/"] = append(srv.tree["/"], fakeEntry{Name: "data.bin", Size: 5})
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-data.bin", 2*time.Second)
	app.Press("id:file-data.bin")
	app.WaitFor("id:preview", time.Second)
}

func TestPreviewBackClosesPreview(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reduce bool
	}{
		{name: "animated"},
		{name: "reduced motion", reduce: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeServer(t)
			srv.tree["/"] = append(srv.tree["/"], fakeEntry{Name: "data.bin", Size: 5})
			app := start(t, seed(srv.URL), nsgotest.Environment(core.Environment{ReduceMotion: tc.reduce}))
			app.WaitFor("id:file-data.bin", 2*time.Second)
			app.Press("id:file-data.bin")
			app.WaitFor("id:preview", time.Second)
			app.Back()
			app.WaitForGone("id:preview", time.Second)
		})
	}
}

// TestScreenshots saves the main screens in both appearances when the tests
// run in a real window (go tool nsgo test -target macos); headless it does
// nothing.
func TestScreenshots(t *testing.T) {
	for _, dark := range []bool{false, true} {
		name := "light"
		if dark {
			name = "dark"
		}
		srv := newFakeServer(t)
		srv.tree["/Docs"] = append(srv.tree["/Docs"], fakeEntry{Name: "photo.jpg", Size: 3 << 20, Type: 5}, fakeEntry{Name: "song.mp3", Size: 4 << 20, Type: 3})
		for i := 1; i <= 40; i++ {
			srv.tree["/Docs"] = append(srv.tree["/Docs"], fakeEntry{Name: "archive-" + itoa(i), IsDir: true})
		}
		app := start(t, seed(srv.URL), nsgotest.Environment(core.Environment{Dark: dark}))
		app.WaitFor("id:file-Docs", 2*time.Second)
		app.Press("id:file-Docs")
		app.WaitFor("id:file-archive-1", 2*time.Second)
		app.Screenshot(name + "/files-list")
		app.Press("id:fab")
		app.WaitFor("id:fab-menu", time.Second)
		app.Screenshot(name + "/fab-menu")
		app.Press("id:fab")
		app.LongPress("id:file-archive-1")
		app.WaitFor("id:select-done", time.Second)
		app.Screenshot(name + "/selection")
		app.Press("id:batch-move")
		app.WaitFor("id:picker-confirm", time.Second)
		app.Screenshot(name + "/picker")
		app.Press("id:picker-back")
		app.Press("id:select-done")
		app.Press("id:view-toggle")
		app.Screenshot(name + "/files-grid")
		app.Press("id:tab-settings")
		app.WaitFor("id:dark-switch", time.Second)
		app.Screenshot(name + "/settings")
		app.Press("id:tab-transfers")
		app.Screenshot(name + "/transfers")
	}
}

func TestMoveWithTheFolderPicker(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:file-Docs")
	app.WaitFor("id:file-notes.txt", 2*time.Second)
	app.LongPress("id:file-notes.txt")
	app.Press("id:batch-move")
	app.WaitFor("id:picker-confirm", time.Second)
	app.WaitFor("id:picker-list >> text:Reports", 2*time.Second)
	app.Press("id:picker-list >> text:Reports")
	app.Press("id:picker-confirm")
	app.WaitUntil(2*time.Second, func() bool { return slices.Contains(srv.log(), "move /Docs/notes.txt /Docs/Reports") })
	app.WaitForGone("id:file-notes.txt", 2*time.Second)
}

func TestOfflineDownloadRemembersTheFolder(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Media", 2*time.Second)
	app.Press("id:file-Media")
	app.WaitFor("id:file-movie.mp4", 2*time.Second)
	app.Press("id:fab")
	app.Press("text:Offline download")
	app.WaitFor("id:offline-urls", time.Second)
	app.Type("id:offline-urls", "https://example.com/a.iso")
	app.WaitFor("text:aria2", 2*time.Second)
	app.Press("id:offline-add")
	app.WaitUntil(2*time.Second, func() bool { return slices.Contains(srv.log(), "offline aria2 /Media https://example.com/a.iso") })
	app.Press("id:fab")
	app.Press("text:Offline download")
	app.WaitFor("id:offline-urls", time.Second)
	app.WaitFor("text:Recently used folders", time.Second)
}

func TestDownloadSavesTheFileAndShowsItDone(t *testing.T) {
	srv := newFakeServer(t)
	dir := t.TempDir()
	app := start(t, seedIn(srv.URL, dir))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:file-Docs")
	app.WaitFor("id:file-notes.txt", 2*time.Second)
	app.LongPress("id:file-notes.txt")
	app.Press("id:batch-download")
	app.WaitUntil(5*time.Second, func() bool {
		b, err := os.ReadFile(filepath.Join(dir, "notes.txt"))
		return err == nil && string(b) == "hello, world"
	})
	app.Press("id:tab-transfers")
	app.WaitFor("text:notes.txt", 2*time.Second)
}

func TestParseLinks(t *testing.T) {
	for in, want := range map[string]bool{
		"https://a/b":                       true,
		"magnet:?xt=urn:btih:abc\nhttp://x": true,
		"ftp://x\n\n  ed2k://y ":            true,
		"not a link":                        false,
		"https://ok\nnope":                  false,
		"":                                  false,
	} {
		if _, ok := parseLinks(in); ok != want {
			t.Errorf("parseLinks(%q) ok = %v", in, ok)
		}
	}
}

func TestTransfersShowOfflineDownloadStatus(t *testing.T) {
	srv := newFakeServer(t)
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "admin")
	app := startWith(t, secrets, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:tab-transfers")
	app.WaitFor("text:Offline downloads", 2*time.Second)
	app.WaitFor("text:Downloading · 42% · [aria2]: downloading", time.Second)
	app.WaitFor("text:Failed: disk is full", time.Second)
	if app.Exists("text:No transfers yet") {
		t.Fatal("offline tasks are transfers too")
	}
	app.Press("id:filter-failed")
	app.WaitForGone("text:Downloading · 42% · [aria2]: downloading", time.Second)
	app.Press("role:button Retry")
	app.WaitUntil(2*time.Second, func() bool { return slices.Contains(srv.log(), "task retry b") })
}

func TestClearFinishedOfflineTasks(t *testing.T) {
	srv := newFakeServer(t)
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "admin")
	app := startWith(t, secrets, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:tab-transfers")
	app.WaitFor("id:offline-clear-done", 2*time.Second)
	app.Press("id:offline-clear-done")
	app.WaitUntil(2*time.Second, func() bool { return slices.Contains(srv.log(), "task clear_done ") })
	app.WaitFor("text:Finished offline tasks cleared", 2*time.Second)
}

// cors lets a browser app on another origin call the server.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Allow-Methods", "*")
		if r.Method == http.MethodOptions {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// TestServeFake keeps a fake server with many files running for trying the
// app by hand: OPENLIST_FAKE=1 go test -run TestServeFake -timeout 1h
func TestServeFake(t *testing.T) {
	if os.Getenv("OPENLIST_FAKE") == "" {
		t.Skip("set OPENLIST_FAKE to serve")
	}
	srv := newFakeServer(t)
	for i := 1; i <= 120; i++ {
		srv.tree["/Docs"] = append(srv.tree["/Docs"], fakeEntry{Name: "report-" + itoa(i) + ".pdf", Size: int64(i) << 14, Type: 4})
		srv.tree["/Docs"] = append(srv.tree["/Docs"], fakeEntry{Name: "folder-" + itoa(i), IsDir: true})
	}
	_ = os.WriteFile(os.Getenv("OPENLIST_FAKE"), []byte(srv.URL), 0o644)
	time.Sleep(time.Hour)
}

func TestSiteTestSignsInAsTheApp(t *testing.T) {
	for token, want := range map[string]string{
		"good":  "Signed in as alice · User",
		"admin": "Signed in as admin · Admin",
		"off":   "Account bob is disabled",
		"":      "Not signed in",
		"stale": "Not signed in",
	} {
		srv := newFakeServer(t)
		secrets := &store.MemorySecrets{}
		if token != "" {
			_ = secrets.Set("s1", token)
		}
		app := startWith(t, secrets, seed(srv.URL))
		app.WaitFor("id:file-Docs", 2*time.Second)
		app.Press("id:tab-settings")
		app.Press("text:Test")
		app.WaitFor("text:"+srv.URL+" · "+want, 2*time.Second)
		if token == "" || token == "stale" {
			app.WaitFor("role:button Sign in", time.Second)
		}
	}
}

func TestSiteTestSaysWhenTheServerIsDown(t *testing.T) {
	srv := newFakeServer(t)
	url := srv.URL
	app := start(t, seed(url))
	app.WaitFor("id:file-Docs", 2*time.Second)
	srv.Close()
	app.Press("id:tab-settings")
	app.Press("text:Test")
	app.WaitUntil(2*time.Second, func() bool {
		for _, s := range app.Texts() {
			if strings.HasPrefix(s, url+" · Can't connect") {
				return true
			}
		}
		return false
	})
}

func TestStartupAsksForAnUnwritableDownloadFolder(t *testing.T) {
	startupChecks = true
	t.Cleanup(func() { startupChecks = false })
	srv := newFakeServer(t)
	dir := readOnlyDir(t)
	app := start(t, seedIn(srv.URL, dir))
	app.WaitFor("id:access-issue", 2*time.Second)
	app.WaitFor("text:Can't save to the download folder", time.Second)
	app.WaitFor("id:access-choose", time.Second)
	app.WaitFor("id:access-settings", time.Second)
	app.Press("id:access-later")
	app.WaitForGone("id:access-issue", time.Second)
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	app.Press("id:fab")
	app.Press("text:Refresh folder")
	app.Press("id:tab-settings")
}

func TestRecheckTellsWhenAllIsInPlace(t *testing.T) {
	startupChecks = true
	t.Cleanup(func() { startupChecks = false })
	srv := newFakeServer(t)
	dir := readOnlyDir(t)
	app := start(t, seedIn(srv.URL, dir))
	app.WaitFor("id:access-recheck", 2*time.Second)
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	app.Press("id:access-recheck")
	app.WaitFor("text:All permissions are in place", 2*time.Second)
	app.WaitForGone("id:access-issue", time.Second)
}

func TestDownloadRefusedByTheSystemAsksForPermission(t *testing.T) {
	srv := newFakeServer(t)
	dir := readOnlyDir(t)
	app := start(t, seedIn(srv.URL, dir))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:file-Docs")
	app.WaitFor("id:file-notes.txt", 2*time.Second)
	app.LongPress("id:file-notes.txt")
	app.Press("id:batch-download")
	app.WaitFor("id:access-issue", 5*time.Second)
	app.WaitFor("text:Can't save to the download folder", time.Second)
	app.Press("id:access-later")
	app.Press("id:tab-transfers")
	app.WaitFor("text:Download failed", 2*time.Second)
}

// TestPermissionScreenshot saves the permission panel when the tests run in a
// real window.
func TestPermissionScreenshot(t *testing.T) {
	startupChecks = true
	t.Cleanup(func() { startupChecks = false })
	srv := newFakeServer(t)
	app := start(t, seedIn(srv.URL, readOnlyDir(t)))
	app.WaitFor("id:access-issue", 2*time.Second)
	app.Screenshot("access/panel")
}

// asAndroid makes the app behave as on Android for the test.
func asAndroid(t *testing.T) {
	old := savesThroughDialog
	savesThroughDialog = func() bool { return true }
	t.Cleanup(func() { savesThroughDialog = old })
}

func TestAndroidChoosesAmongTheSharedFolders(t *testing.T) {
	asAndroid(t)
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.Press("id:tab-settings")
	app.Press("id:local-dir-change")
	app.WaitFor("text:Documents/OpenList", time.Second)
	app.WaitFor("text:Ask for each download", time.Second)
	app.Press("text:Documents/OpenList")
	want := androidFolderDir("Documents")
	app.WaitUntil(time.Second, func() bool { return slices.Contains(app.Texts(), want) })
	app.Press("id:local-dir-change")
	app.Press("text:Ask for each download")
	app.WaitUntil(time.Second, func() bool {
		return slices.Contains(app.Texts(), "Ask for each download") && !slices.Contains(app.Texts(), "Documents/OpenList")
	})
}

func TestAndroidSavesStraightIntoAFolderItCanWrite(t *testing.T) {
	asAndroid(t)
	srv := newFakeServer(t)
	dir := t.TempDir()
	app := start(t, seedIn(srv.URL, dir))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:file-Docs")
	app.WaitFor("id:file-notes.txt", 2*time.Second)
	app.LongPress("id:file-notes.txt")
	app.Press("id:batch-download")
	app.WaitUntil(5*time.Second, func() bool {
		b, err := os.ReadFile(filepath.Join(dir, "notes.txt"))
		return err == nil && string(b) == "hello, world"
	})
}

func TestSecretsFolderOfEachSystem(t *testing.T) {
	cfg := func() (string, error) { return "/home/u/.config", nil }
	noCfg := func() (string, error) { return "", errors.New("neither $XDG_CONFIG_HOME nor $HOME are defined") }
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	// Android has no config folder to find, and its files folder is passed in.
	if got := secretsDirIn(env(map[string]string{"NSGO_DATA_DIR": "/data/user/0/app/files"}), noCfg); got != filepath.FromSlash("/data/user/0/app/files/openlist-client") {
		t.Errorf("android: %q", got)
	}
	if got := secretsDirIn(env(nil), cfg); got != filepath.FromSlash("/home/u/.config/openlist-client") {
		t.Errorf("desktop: %q", got)
	}
	if got := secretsDirIn(env(nil), noCfg); got != "" {
		t.Errorf("browser: %q", got)
	}
}

func TestSignOutDeletesTheSavedLoginAndNothingElseDoes(t *testing.T) {
	srv := newFakeServer(t)
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "tok-1")
	app := startWith(t, secrets, seed(srv.URL))
	app.Press("id:tab-settings")
	// Testing the site and switching tabs keep the login.
	app.Press("text:Test")
	app.Press("id:tab-files")
	app.Press("id:tab-settings")
	if _, ok := secrets.Get("s1"); !ok {
		t.Fatal("the login went without the user signing out")
	}
	app.Press("text:Sign out")
	app.WaitFor("text:Signed out of Home; the login saved on this device is deleted", time.Second)
	if _, ok := secrets.Get("s1"); ok {
		t.Fatal("the login is still saved after signing out")
	}
	app.WaitForGone("text:Sign out", time.Second)
}

func TestSearchEmptyServerHitsDoesNotCrawlFolders(t *testing.T) {
	var listCalls, searchCalls int
	var mu sync.Mutex
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success", "data": data})
	}
	mux.HandleFunc("/api/fs/list", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		listCalls++
		mu.Unlock()
		reply(w, map[string]any{"content": []fakeEntry{
			{Name: "Docs", IsDir: true, Mod: "2026-01-02T03:04:05Z"},
			{Name: "Sub", IsDir: true, Mod: "2026-01-02T03:04:05Z"},
		}, "total": 2, "provider": "Local"})
	})
	mux.HandleFunc("/api/fs/search", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		searchCalls++
		mu.Unlock()
		reply(w, map[string]any{"content": []any{}, "total": 0})
	})
	srv := httptest.NewServer(cors(mux))
	t.Cleanup(srv.Close)

	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	mu.Lock()
	beforeLists := listCalls
	mu.Unlock()

	app.Press("text:Everywhere")
	app.Type("id:search", "nonexistent-item")
	app.Advance(time.Second)
	app.WaitFor("text:No matching files", 3*time.Second)

	mu.Lock()
	afterLists := listCalls
	gotSearch := searchCalls
	mu.Unlock()
	if gotSearch == 0 {
		t.Fatal("expected /api/fs/search to be called")
	}
	if afterLists != beforeLists {
		t.Fatalf("empty server search fell back to crawling %d folder(s)", afterLists-beforeLists)
	}
}

func TestMkdirRejectsPathTraversal(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:fab")
	app.Press("role:button New folder")
	app.Type("id:mkdir-input", "../escape")
	app.Press("id:mkdir-confirm")
	app.WaitFor("text:Enter a folder name without / or \\", time.Second)
	if got := srv.log(); len(got) != 0 {
		t.Fatalf("expected no server mkdir call, got %v", got)
	}
}

func TestMoveBlocksMovingFolderIntoItselfOrSubfolder(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:file-Docs")
	app.WaitFor("id:file-Reports", 2*time.Second)
	app.LongPress("id:file-Reports")
	app.Press("id:batch-move")
	app.WaitFor("id:picker-confirm", time.Second)
	app.WaitFor("id:picker-list >> text:Reports", 2*time.Second)
	app.Press("id:picker-list >> text:Reports")
	app.WaitFor("text:Already in this folder", time.Second)
	app.Press("id:picker-back")
	app.WaitForGone("id:picker-confirm", time.Second)
	if got := srv.log(); len(got) != 0 {
		t.Fatalf("folder was moved into itself: %v", got)
	}
}

func TestResumedDownloadWaitsForVaultTokens(t *testing.T) {
	var sawAuth string
	var mu sync.Mutex
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success", "data": data})
	}
	mux.HandleFunc("/api/fs/list", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"content": []fakeEntry{{Name: "secret.txt", Size: 5}}, "total": 1, "provider": "Local"})
	})
	mux.HandleFunc("/api/fs/get", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sawAuth = r.Header.Get("Authorization")
		mu.Unlock()
		if r.Header.Get("Authorization") != "good" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "unauthorized"})
			return
		}
		reply(w, map[string]any{"name": "secret.txt", "size": 5, "raw_url": "http://" + r.Host + "/d/secret.txt"})
	})
	mux.HandleFunc("/d/secret.txt", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello"))
	})
	srv := httptest.NewServer(cors(mux))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	b := newFakeSecrets(map[string]string{"s1": "good"})
	b.gate = make(chan struct{})
	sites, _ := json.Marshal(map[string]any{"version": 1, "value": []store.Site{{ID: "s1", Name: "Home", URL: srv.URL, Settings: store.SiteSettings{LocalDir: dir}}}})
	tasks, _ := json.Marshal(map[string]any{"version": 1, "value": []map[string]any{{
		"id": "tr-restored-1", "name": "secret.txt", "direction": "download",
		"siteId": "s1", "siteName": "Home", "remotePath": "/secret.txt", "localPath": dir, "total": 5, "status": "paused",
	}}})
	app := startWith(t, newVault(b, nil), nsgotest.Storage(map[string]string{
		"sites": string(sites), "currentSite": `{"version":1,"value":"s1"}`, "transfers": string(tasks),
	}))
	app.Press("id:tab-transfers")
	app.WaitFor("text:secret.txt", time.Second)
	app.Press("role:button Resume")
	app.Advance(100 * time.Millisecond)
	close(b.gate)
	app.WaitUntil(3*time.Second, func() bool {
		got, err := os.ReadFile(filepath.Join(dir, "secret.txt"))
		return err == nil && string(got) == "hello"
	})
	mu.Lock()
	defer mu.Unlock()
	if sawAuth != "good" {
		t.Fatalf("download ran with auth %q, want good", sawAuth)
	}
}

func TestOfflineTaskNameStripsMarkdownLinks(t *testing.T) {
	for in, want := range map[string]string{
		"transfer [](/downloads/SimpleHttp/54a70e34-4a7a-41ec-834b-d2b3b74a170e/settings) to [/local](/)": "transfer settings to /local",
		"transfer [archive.zip](/downloads/aria2/123/archive.zip) to [/Media](/Media)":                    "transfer archive.zip to /Media",
		"download http://127.0.0.1:5244/api/public/settings to (/local)":                                  "download http://127.0.0.1:5244/api/public/settings to (/local)",
		"[aria2]: downloading": "[aria2]: downloading",
	} {
		if got := offlineTaskName(in); got != want {
			t.Errorf("offlineTaskName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSheetFooterStaysAboveKeyboard(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL), nsgotest.Size(402, 874), nsgotest.Environment(core.Environment{
		SafeArea: core.Edges{Top: 59, Bottom: 34},
	}))
	app.WaitFor("id:file-Media", 2*time.Second)
	app.Press("id:file-Media")
	app.WaitFor("id:file-movie.mp4", 2*time.Second)
	app.Press("id:fab")
	app.Press("text:Offline download")
	app.WaitFor("id:offline-add", time.Second)
	app.SetEnvironment(core.Environment{
		SafeArea:       core.Edges{Top: 59, Bottom: 34},
		KeyboardHeight: 336,
	})
	windowY := func(v *nsgotest.View) core.Points {
		y := v.Frame.Origin.Y
		for p := v.Parent; p != nil; p = p.Parent {
			y += p.Frame.Origin.Y - p.Offset.Y
		}
		return y
	}
	app.WaitUntil(time.Second, func() bool {
		btn := app.Find("id:offline-add")
		urls := app.Find("id:offline-urls")
		keyboardTop := core.Points(874 - 336)
		return windowY(btn)+btn.Frame.Size.Height <= keyboardTop && windowY(urls) >= 59
	})
}

func TestHeaderAddSiteAndSitesSheetTopAction(t *testing.T) {
	srv := newFakeServer(t)
	var sitesList []store.Site
	for i := 0; i < 12; i++ {
		sitesList = append(sitesList, store.Site{ID: "s" + itoa(i+1), Name: "Node-" + string(rune('A'+i)), URL: srv.URL})
	}
	rawSites, _ := json.Marshal(map[string]any{"version": 1, "value": sitesList})
	windowY := func(v *nsgotest.View) core.Points {
		y := v.Frame.Origin.Y
		for p := v.Parent; p != nil; p = p.Parent {
			y += p.Frame.Origin.Y - p.Offset.Y
		}
		return y
	}

	for _, tc := range []struct {
		name      string
		w, h      core.Points
		directAdd bool
	}{
		{"phone", 390, 844, true},
		{"desktop", 960, 720, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := start(t,
				nsgotest.Size(tc.w, tc.h),
				nsgotest.Storage(map[string]string{"sites": string(rawSites), "currentSite": `{"version":1,"value":"s1"}`}),
			)
			app.WaitFor("id:header-add-site", 2*time.Second)
			if tc.directAdd {
				app.Press("id:header-add-site")
				app.WaitFor("id:site-url", time.Second)
				app.Press("role:button Cancel")
				app.WaitForGone("id:site-url", time.Second)
			}

			app.Press("id:site-pill")
			app.WaitFor("id:add-new-site", time.Second)
			addBtn := app.Find("id:add-new-site")
			secondRow := app.Find("role:dialog >> text:Node-B")
			if !(windowY(addBtn) < windowY(secondRow)) {
				t.Fatalf("%s: add-new-site Y=%v should sit above site list Y=%v without scrolling",
					tc.name, windowY(addBtn), windowY(secondRow))
			}
			app.Press("id:add-new-site")
			app.WaitFor("id:site-url", time.Second)
		})
	}
}

func TestParentDirButtonNavigatesUpAndDisablesAtRoot(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	if !app.Find("id:parent-dir").Props.Disabled {
		t.Fatal("parent-dir button should be disabled at root /")
	}

	app.Press("id:file-Docs")
	app.WaitFor("id:file-Reports", 2*time.Second)
	if app.Find("id:parent-dir").Props.Disabled {
		t.Fatal("parent-dir button should be enabled inside /Docs")
	}

	app.Press("id:file-Reports")
	app.WaitFor("text:This folder is empty", 2*time.Second)
	app.Press("id:parent-dir")
	app.WaitFor("id:file-notes.txt", 2*time.Second)

	app.Press("id:parent-dir")
	app.WaitFor("id:file-Media", 2*time.Second)
	if !app.Find("id:parent-dir").Props.Disabled {
		t.Fatal("parent-dir button should be disabled again at root /")
	}
}

func TestCollapsedDefaultSiteShowsActionsWithoutExpanding(t *testing.T) {
	srv := newFakeServer(t)
	sites, _ := json.Marshal(map[string]any{"version": 1, "value": []store.Site{
		{ID: "s0", Name: "Office", URL: srv.URL},
		{ID: "s1", Name: "Home", URL: srv.URL},
	}})
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "good")
	app := startWith(t, secrets, nsgotest.Storage(map[string]string{
		"sites": string(sites), "currentSite": `{"version":1,"value":"s1"}`,
	}))
	app.Press("id:tab-settings")
	app.WaitFor("text:Home", time.Second)
	if app.Exists("text:Office") {
		t.Fatal("non-active site should stay hidden while collapsed")
	}
	app.WaitFor("role:button Test", time.Second)
	app.WaitFor("role:button Sign out", time.Second)
	app.WaitFor("role:button Delete", time.Second)
}

func TestDesktopLocalDirUsesFolderPickerNotTextInput(t *testing.T) {
	srv := newFakeServer(t)
	picked := t.TempDir()
	app := start(t,
		seed(srv.URL),
		nsgotest.Size(960, 720),
		nsgotest.Environment(core.Environment{OS: core.OSMacOS, Idiom: core.IdiomDesktop}),
	)
	app.PickDirectories = func(nsgotest.DirectoryPick) []core.Directory {
		return []core.Directory{{Path: picked}}
	}
	app.Press("id:tab-settings")
	app.WaitFor("id:local-dir-change", time.Second)
	app.Press("id:local-dir-change")
	app.WaitUntil(time.Second, func() bool {
		return len(app.DirectoryPicks) == 1 && slices.Contains(app.Texts(), picked)
	})
}

// A token that expired is replaced by signing in with the account kept for
// the site, so the user is not asked for anything.
func TestExpiredTokenSignsInAgainWithTheSavedLogin(t *testing.T) {
	srv := newFakeServer(t)
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "stale")
	_ = secrets.SetLogin("s1", store.Account{User: "alice", Pass: "secret"})
	app := startWith(t, secrets, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:tab-settings")
	app.Press("text:Test")
	app.WaitFor("text:"+srv.URL+" · Signed in as alice · User", 2*time.Second)
	app.WaitFor("text:Home: the sign-in expired and the app signed in again", time.Second)
	if tok, _ := secrets.Get("s1"); tok != "good" {
		t.Fatalf("the token kept is %q, want the one the site gave", tok)
	}
	if n := strings.Count(strings.Join(srv.log(), "\n"), "login alice"); n != 1 {
		t.Fatalf("the app signed in %d times, want 1", n)
	}
}

// A saved login that no longer works says so, and the sign-in sheet opens
// with the username already there: typing the new password is enough.
func TestFailedReloginAsksForThePassword(t *testing.T) {
	srv := newFakeServer(t)
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "stale")
	_ = secrets.SetLogin("s1", store.Account{User: "alice", Pass: "old"})
	app := startWith(t, secrets, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:tab-settings")
	app.Press("text:Test")
	app.WaitFor("text:"+srv.URL+" · Automatic sign-in failed; enter the password again", 2*time.Second)
	app.WaitFor("text:Home: automatic sign-in failed. Enter the password.", time.Second)
	app.Press("role:button Sign in again")
	app.WaitFor("text:Sign in to this site again", time.Second)
	app.WaitFor("text:The sign-in expired, and the saved login could not renew it. Enter your password to continue.", time.Second)
	// The username was filled in from the saved login, so the password alone
	// is enough.
	app.Type("id:signin-pass", "secret")
	app.Press("id:signin-confirm")
	app.WaitFor("text:Signed in", 2*time.Second)
	if tok, _ := secrets.Get("s1"); tok != "good" {
		t.Fatalf("the token kept is %q, want the one the site gave", tok)
	}
	if acct, ok := secrets.Login("s1"); !ok || acct.Pass != "secret" {
		t.Fatalf("the account kept is %+v, %v; want the new password", acct, ok)
	}
}

// A site added with an access token keeps no account: the app cannot sign in
// again by itself, and the token is all it has.
func TestSiteAddedWithATokenKeepsNoLogin(t *testing.T) {
	srv := newFakeServer(t)
	secrets := &store.MemorySecrets{}
	app := startWith(t, secrets)
	app.Press("id:add-site")
	app.Type("id:site-name", "Token site")
	app.Type("id:site-url", srv.URL)
	app.Press("id:login-mode-token")
	app.Type("id:site-token", "good")
	app.Press("id:site-save")
	app.WaitFor("id:file-Docs", 2*time.Second)
	saved := savedSites(t, app)
	if len(saved) != 1 {
		t.Fatalf("saved %d sites, want 1", len(saved))
	}
	if tok, ok := secrets.Get(saved[0].ID); !ok || tok != "good" {
		t.Fatalf("the token kept is %q, %v", tok, ok)
	}
	if _, ok := secrets.Login(saved[0].ID); ok {
		t.Fatal("a site added with a token kept an account")
	}
}

// Requests that meet the expired token together wait for one sign-in, not one
// each.
func TestConcurrentRequestsShareOneSignIn(t *testing.T) {
	srv := newFakeServer(t)
	srv.loginDelay = 100 * time.Millisecond
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "stale")
	_ = secrets.SetLogin("s1", store.Account{User: "alice", Pass: "secret"})
	app, state := startWithApp(t, secrets, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)

	site := store.Site{ID: "s1", Name: "Home", URL: srv.URL}
	ready := make(chan struct{})
	tokens, errs := make([]string, 2), make([]error, 2)
	var wg sync.WaitGroup
	for i := range tokens {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-ready
			tokens[i], errs[i] = state.relogin(context.Background(), site, "stale")
		}(i)
	}
	close(ready)
	wg.Wait()
	for i := range tokens {
		if errs[i] != nil || tokens[i] != "good" {
			t.Fatalf("relogin %d = %q, %v", i, tokens[i], errs[i])
		}
	}
	if n := strings.Count(strings.Join(srv.log(), "\n"), "login alice"); n != 1 {
		t.Fatalf("the app signed in %d times, want 1", n)
	}
}

// A normal account is not an admin: the app does not read the admin-only task
// list for it at all, and says on the Transfers page why there is nothing to
// show.
func TestNormalUserDoesNotReadTheAdminTaskList(t *testing.T) {
	srv := newFakeServer(t)
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "good")
	_ = secrets.SetLogin("s1", store.Account{User: "alice", Pass: "secret"})
	app := startWith(t, secrets, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:tab-transfers")
	app.WaitFor("text:Sign in with an admin account to see offline download progress.", 2*time.Second)
	if n := srv.adminTaskReads(); n != 0 {
		t.Fatalf("the app read the admin-only task list %d times for a normal account, want 0", n)
	}
	if n := strings.Count(strings.Join(srv.log(), "\n"), "login alice"); n != 0 {
		t.Fatalf("the app signed in %d times for a normal account, want 0", n)
	}
	if texts := app.Texts(); slices.Contains(texts, "Home: the sign-in expired and the app signed in again") {
		t.Fatal("a normal account was reported as an expired sign-in")
	}
}

// A 403 from the task list says the account is no admin, not that the token
// expired, as when it was demoted after the role was read: the app must not
// sign in again for it.
func TestRefusedAdminTaskListDoesNotSignInAgain(t *testing.T) {
	srv := newFakeServer(t)
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "demoted")
	_ = secrets.SetLogin("s1", store.Account{User: "alice", Pass: "secret"})
	app := startWith(t, secrets, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:tab-transfers")
	app.WaitFor("text:Sign in with an admin account to see offline download progress.", 2*time.Second)
	if n := srv.adminTaskReads(); n == 0 {
		t.Fatal("the task list was not read for an account the site calls an admin")
	}
	if n := strings.Count(strings.Join(srv.log(), "\n"), "login alice"); n != 0 {
		t.Fatalf("the app signed in %d times for a refused admin call, want 0", n)
	}
	if texts := app.Texts(); slices.Contains(texts, "Home: the sign-in expired and the app signed in again") {
		t.Fatal("a refused admin call was reported as an expired sign-in")
	}
}

// A token a sign-in just returned is used for the requests that meet the old
// one: signing in again for each of them, one after another, would flood the
// screens with sign-in notices.
func TestReloginReusesTheTokenItJustReturned(t *testing.T) {
	srv := newFakeServer(t)
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "stale")
	_ = secrets.SetLogin("s1", store.Account{User: "alice", Pass: "secret"})
	app, state := startWithApp(t, secrets, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)

	site := store.Site{ID: "s1", Name: "Home", URL: srv.URL}
	for i := 0; i < 3; i++ {
		tok, err := state.relogin(context.Background(), site, "stale")
		if err != nil || tok != "good" {
			t.Fatalf("relogin %d = %q, %v", i, tok, err)
		}
	}
	if n := strings.Count(strings.Join(srv.log(), "\n"), "login alice"); n != 1 {
		t.Fatalf("the app signed in %d times, want 1", n)
	}
}

// A sign-in that failed is not tried again on every request: the site may
// count the failures and lock the account out.
func TestFailedReloginWaitsBeforeTryingAgain(t *testing.T) {
	srv := newFakeServer(t)
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "stale")
	_ = secrets.SetLogin("s1", store.Account{User: "alice", Pass: "wrong"})
	app, state := startWithApp(t, secrets, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)

	site := store.Site{ID: "s1", Name: "Home", URL: srv.URL}
	for i := 0; i < 3; i++ {
		if _, err := state.relogin(context.Background(), site, "stale"); err == nil {
			t.Fatalf("relogin %d succeeded with a wrong password", i)
		}
	}
	if n := strings.Count(strings.Join(srv.log(), "\n"), "login alice"); n != 1 {
		t.Fatalf("the app signed in %d times after a failed sign-in, want 1", n)
	}
}

func timeUntil(t *testing.T, app *nsgotest.App, sel string, limit time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	app.WaitFor(sel, limit)
	return time.Since(start)
}

func TestStartupWaitsForTheFolderRead(t *testing.T) {
	const delay = 600 * time.Millisecond
	srv := newFakeServer(t)
	srv.listDelay = delay
	app := start(t, seed(srv.URL))
	took := timeUntil(t, app, "id:file-Docs", 3*time.Second)
	t.Logf("cold start with a %s folder read showed Docs in %s", delay, took)
	if took < delay-50*time.Millisecond {
		t.Fatalf("Docs appeared in %s, before the delayed folder read finished", took)
	}
}

func TestStartupWaitsForTheSecureStore(t *testing.T) {
	const delay = 600 * time.Millisecond
	srv := newFakeServer(t)
	b := newFakeSecrets(map[string]string{"s1": "good"})
	b.gate = make(chan struct{})
	go func() {
		time.Sleep(delay)
		close(b.gate)
	}()
	app := startWith(t, newVault(b, nil), seed(srv.URL))
	took := timeUntil(t, app, "id:file-Docs", 3*time.Second)
	t.Logf("start with a %s secure-store read showed Docs in %s", delay, took)
	if took < delay-50*time.Millisecond {
		t.Fatalf("Docs appeared in %s, before the secure store answered", took)
	}
}

func TestSavedFolderShowsBeforeTheFolderRead(t *testing.T) {
	srv := newFakeServer(t)
	srv.listDelay = 600 * time.Millisecond
	app := start(t, seedCachedRoot(srv.URL))
	took := timeUntil(t, app, "id:file-Docs", time.Second)
	t.Logf("restart with a saved folder and a 600ms read showed Docs in %s", took)
	if took >= 400*time.Millisecond {
		t.Fatalf("Docs waited %s for the folder read, want the saved listing first", took)
	}
}

func TestSavedFolderShowsBeforeTheSecureStore(t *testing.T) {
	srv := newFakeServer(t)
	b := newFakeSecrets(map[string]string{"s1": "good"})
	b.gate = make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-b.gate:
		default:
			close(b.gate)
		}
	})
	app := startWith(t, newVault(b, nil), seedCachedRoot(srv.URL))
	took := timeUntil(t, app, "id:file-Docs", time.Second)
	t.Logf("restart with a saved folder and a blocked secure store showed Docs in %s", took)
	if took >= 400*time.Millisecond {
		t.Fatalf("Docs waited %s for the secure store, want the saved listing first", took)
	}
}

func TestFolderReadIsKeptForTheNextStart(t *testing.T) {
	srv := newFakeServer(t)
	app, state := startWithApp(t, &store.MemorySecrets{}, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.WaitUntil(time.Second, func() bool {
		saved := state.cacheStore.GetUntracked()
		_, ok := saved.Folders[srv.URL+"|/"]
		return ok
	})
}

func TestVaultWaitWithoutCacheShowsLoading(t *testing.T) {
	srv := newFakeServer(t)
	b := newFakeSecrets(map[string]string{"s1": "good"})
	b.gate = make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-b.gate:
		default:
			close(b.gate)
		}
	})
	app := startWith(t, newVault(b, nil), seed(srv.URL))
	app.WaitUntil(time.Second, func() bool {
		for _, s := range app.Texts() {
			if s == "Loading..." {
				return true
			}
		}
		return false
	})
	for _, s := range app.Texts() {
		if s == "Docs" {
			t.Fatal("the folder was shown before the store answered")
		}
	}
}

func TestBackGoesToTheParentFolder(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:file-Docs")
	app.WaitFor("id:file-notes.txt", 2*time.Second)
	app.Back()
	app.WaitFor("id:file-Docs", 2*time.Second)
}

func TestRefreshFailureIsNotCalledARefresh(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	srv.mu.Lock()
	srv.failList = true
	srv.mu.Unlock()
	app.Press("id:fab")
	app.WaitFor("text:Refresh folder", time.Second)
	app.Press("text:Refresh folder")
	app.WaitFor("text:disk is offline", 3*time.Second)
	for _, s := range app.Texts() {
		if s == "Folder refreshed" {
			t.Fatal("a failed refresh was announced as a success")
		}
	}
}

func TestFetchPreviewReadsImageBytes(t *testing.T) {
	srv := newFakeServer(t)
	d, err := fetchPreview(context.Background(), previewReq{
		Client: &openlist.Client{BaseURL: srv.URL},
		Item:   browse.Item{Name: "photo.jpg", Path: "/Docs/photo.jpg"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(d.Image) != "hello, world" {
		t.Fatalf("preview image bytes = %q, want the file body", d.Image)
	}
}

func TestErrTextHidesDialErrors(t *testing.T) {
	err := errors.New(`Post "http://10.0.2.2:5244/api/fs/mkdir": dial tcp 10.0.2.2:5244: connect: connection refused`)
	if got := errText(nil, err); got != "Could not reach the server" {
		t.Fatalf("errText = %q", got)
	}
}

func TestBackFromSettingsReturnsToFiles(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:tab-settings")
	app.WaitFor("text:Sites and settings", time.Second)
	app.Back()
	app.WaitFor("id:file-Docs", 2*time.Second)
}

func TestNewFileRejectsSlashInTheName(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:fab")
	app.Press("role:button New file")
	app.Type("id:newfile-name", "a/b.txt")
	app.Press("id:newfile-confirm")
	app.WaitFor(`text:Enter a file name without / or \`, time.Second)
}

func TestSiteAuthHeadersStayOnTheSiteHost(t *testing.T) {
	base := "https://pan.example.com"
	if got := siteAuthHeaders(base, base+"/p/a.mp4", "tok"); got["Authorization"] != "tok" {
		t.Fatalf("same host headers = %v", got)
	}
	if got := siteAuthHeaders(base, "https://cdn.example/a.mp4", "tok"); got != nil {
		t.Fatalf("CDN headers = %v, want none", got)
	}
	if got := siteAuthHeaders(base, "http://pan.example.com/p/a.mp4", "tok"); got != nil {
		t.Fatalf("http downgrade headers = %v, want none", got)
	}
}

func TestFileListKeepsOrderAfterLeavingTab(t *testing.T) {
	srv := newFakeServer(t)
	app := start(t, seed(srv.URL))
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.WaitFor("id:file-Media", time.Second)
	before := listedNames(app.Texts(), "Docs", "Media")
	if !slices.Equal(before, []string{"Docs", "Media"}) {
		t.Fatalf("root order = %v, want Docs then Media", before)
	}
	app.Press("id:tab-settings")
	app.WaitFor("text:Sites and settings", time.Second)
	app.Press("id:tab-files")
	app.WaitFor("id:file-Docs", 2*time.Second)
	after := listedNames(app.Texts(), "Docs", "Media")
	if !slices.Equal(after, before) {
		t.Fatalf("root order after leaving Files = %v, want %v", after, before)
	}
}

func listedNames(texts []string, names ...string) []string {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var got []string
	for _, s := range texts {
		if want[s] {
			got = append(got, s)
		}
	}
	return got
}

func TestOfflineSuccessRefreshesCurrentFolder(t *testing.T) {
	srv := newFakeServer(t)
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "admin")
	app := startWith(t, secrets, seed(srv.URL))
	app.WaitFor("id:file-Media", 2*time.Second)
	app.Press("id:file-Media")
	app.WaitFor("id:file-movie.mp4", 2*time.Second)
	app.WaitUntil(3*time.Second, func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.taskReads >= 1
	})
	srv.mu.Lock()
	srv.offlineUndone = []map[string]any{}
	srv.offlineDone = []map[string]any{
		{"id": "a", "name": "download a.iso to (/Media)", "state": 2, "progress": 100},
		{"id": "b", "name": "download b.iso to (/Media)", "state": 7, "error": "disk is full", "progress": 10},
		{"id": "c", "name": "download c.iso to (/Media)", "state": 2, "progress": 100},
	}
	srv.tree["/Media"] = append(srv.tree["/Media"], fakeEntry{Name: "landed.iso", Size: 9})
	srv.mu.Unlock()
	app.WaitFor("id:file-landed.iso", 8*time.Second)
}

func TestTransferBannerCountsLocalTransfersOnly(t *testing.T) {
	srv := newFakeServer(t)
	dir := t.TempDir()
	prefs, _ := json.Marshal(map[string]any{"version": 1, "value": store.Prefs{
		View: store.ViewList, Sort: store.SortName,
		Notifications: store.NotifyPrefs{Set: true, Master: true, Asked: true, Requested: true},
	}})
	sites, _ := json.Marshal(map[string]any{"version": 1, "value": []store.Site{
		{ID: "s1", Name: "Home", URL: srv.URL, Settings: store.SiteSettings{LocalDir: dir}},
	}})
	secrets := &store.MemorySecrets{}
	_ = secrets.Set("s1", "admin")
	app := startWith(t, secrets, nsgotest.Storage(map[string]string{
		"sites": string(sites), "currentSite": `{"version":1,"value":"s1"}`, "prefs": string(prefs),
	}))
	app.NotificationPermission = core.NotificationsGranted
	app.WaitFor("id:file-Docs", 2*time.Second)
	app.Press("id:file-Docs")
	app.WaitFor("id:file-notes.txt", 2*time.Second)
	app.LongPress("id:file-notes.txt")
	app.Press("id:batch-download")
	app.WaitUntil(5*time.Second, func() bool {
		b, err := os.ReadFile(filepath.Join(dir, "notes.txt"))
		return err == nil && string(b) == "hello, world"
	})
	app.WaitUntil(3*time.Second, func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.taskReads >= 1
	})
	srv.mu.Lock()
	srv.offlineUndone = []map[string]any{}
	srv.offlineDone = []map[string]any{
		{"id": "a", "name": "download a.iso to (/Media)", "state": 2, "progress": 100},
		{"id": "b", "name": "download b.iso to (/Media)", "state": 7, "error": "disk is full", "progress": 10},
		{"id": "c", "name": "download c.iso to (/Media)", "state": 2, "progress": 100},
	}
	srv.mu.Unlock()
	app.WaitUntil(8*time.Second, func() bool {
		for _, n := range app.Notifications {
			if strings.Contains(n.Title, "a.iso") {
				return true
			}
		}
		return false
	})
	app.Press("id:tab-transfers")
	app.WaitFor("id:transfer-banner", 2*time.Second)
	app.WaitFor("text:1 task completed", time.Second)
	if app.Exists("text:2 tasks completed") {
		t.Fatal("transfer banner counted an offline task")
	}
}
