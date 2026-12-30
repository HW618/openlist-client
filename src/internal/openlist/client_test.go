package openlist

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fake is a stand-in OpenList server recording what it was asked.
type fake struct {
	t      *testing.T
	srv    *httptest.Server
	auth   string
	bodies map[string]map[string]any
	put    string
	putTo  string
}

func newFake(t *testing.T) (*fake, *Client) {
	f := &fake{t: t, bodies: map[string]map[string]any{}}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, code int, msg string, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": msg, "data": data})
	}
	handle := func(route string, answer func(body map[string]any) (int, string, any)) {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			f.auth = r.Header.Get("Authorization")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.bodies[route] = body
			code, msg, data := answer(body)
			reply(w, code, msg, data)
		})
	}
	handle("/api/auth/login", func(b map[string]any) (int, string, any) {
		if b["password"] != "secret" {
			return 400, "password is incorrect", nil
		}
		return 200, "success", map[string]any{"token": "tok-1"}
	})
	handle("/api/fs/list", func(b map[string]any) (int, string, any) {
		if f.auth == "" && b["path"] == "/private" {
			return 401, "guest is disabled", nil
		}
		return 200, "success", map[string]any{"total": 2, "provider": "Local", "content": []map[string]any{
			{"name": "docs", "is_dir": true, "type": 1, "modified": "2026-11-18T09:12:00Z"},
			{"name": "movie.mp4", "size": 1234, "type": 2, "modified": "2026-11-18T09:13:00Z", "sign": "abc"},
		}}
	})
	handle("/api/fs/get", func(b map[string]any) (int, string, any) {
		return 200, "success", map[string]any{"name": "movie.mp4", "size": 1234, "raw_url": "/d/movie.mp4?sign=abc"}
	})
	for _, op := range []string{"mkdir", "rename", "remove", "move", "copy", "add_offline_download"} {
		handle("/api/fs/"+op, func(map[string]any) (int, string, any) { return 200, "success", nil })
	}
	handle("/api/public/offline_download_tools", func(map[string]any) (int, string, any) {
		return 200, "success", []string{"aria2", "qBittorrent"}
	})
	mux.HandleFunc("/api/fs/put", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.put, f.putTo = string(b), r.Header.Get("File-Path")
		reply(w, 200, "success", nil)
	})
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "pong") })
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f, &Client{BaseURL: f.srv.URL, Token: "tok-0"}
}

func TestLogin(t *testing.T) {
	_, c := newFake(t)
	tok, err := c.Login(context.Background(), "admin", "secret")
	if err != nil || tok != "tok-1" {
		t.Fatalf("Login = %q, %v", tok, err)
	}
	_, err = c.Login(context.Background(), "admin", "wrong")
	var api *APIError
	if err == nil || !strings.Contains(err.Error(), "password is incorrect") {
		t.Fatalf("a wrong password gave %v", err)
	}
	_ = api
}

func TestListSendsTokenAndDecodes(t *testing.T) {
	f, c := newFake(t)
	l, err := c.List(context.Background(), "mnt/a/", true)
	if err != nil {
		t.Fatal(err)
	}
	if f.auth != "tok-0" || f.bodies["/api/fs/list"]["path"] != "/mnt/a" || f.bodies["/api/fs/list"]["refresh"] != true {
		t.Fatalf("request = %v, auth %q", f.bodies["/api/fs/list"], f.auth)
	}
	if len(l.Entries) != 2 || l.Provider != "Local" {
		t.Fatalf("listing = %+v", l)
	}
	if l.Entries[0].Kind() != KindFolder || l.Entries[1].Kind() != KindVideo || l.Entries[1].Sign != "abc" {
		t.Fatalf("entries = %+v", l.Entries)
	}
}

func TestUnauthorized(t *testing.T) {
	_, c := newFake(t)
	c.Token = ""
	_, err := c.List(context.Background(), "/private", false)
	if !Unauthorized(err) {
		t.Fatalf("List without a token gave %v", err)
	}
}

func TestListMakesThumbAbsolute(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/fs/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success", "data": map[string]any{
			"content": []map[string]any{{"name": "photo.jpg", "type": 5, "thumb": "/thumb/photo.jpg"}},
		}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL}
	l, err := c.List(context.Background(), "/", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Entries) != 1 || l.Entries[0].Thumb != srv.URL+"/thumb/photo.jpg" {
		t.Fatalf("thumb = %+v", l.Entries)
	}
}

func TestGetMakesRawURLAbsolute(t *testing.T) {
	f, c := newFake(t)
	o, err := c.Get(context.Background(), "/movie.mp4")
	if err != nil || o.RawURL != f.srv.URL+"/d/movie.mp4?sign=abc" {
		t.Fatalf("Get = %+v, %v", o, err)
	}
}

func TestChangesSendTheirArguments(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	if err := c.Move(ctx, "/a", "/b", []string{"x", "y"}); err != nil {
		t.Fatal(err)
	}
	m := f.bodies["/api/fs/move"]
	if m["src_dir"] != "/a" || m["dst_dir"] != "/b" || len(m["names"].([]any)) != 2 {
		t.Fatalf("move body = %v", m)
	}
	if err := c.Rename(ctx, "/a/x", "z"); err != nil || f.bodies["/api/fs/rename"]["name"] != "z" {
		t.Fatalf("rename: %v %v", err, f.bodies["/api/fs/rename"])
	}
	if err := c.Remove(ctx, "/a", []string{"x"}); err != nil || f.bodies["/api/fs/remove"]["dir"] != "/a" {
		t.Fatalf("remove: %v", err)
	}
	if err := c.Mkdir(ctx, "/a/new"); err != nil || f.bodies["/api/fs/mkdir"]["path"] != "/a/new" {
		t.Fatalf("mkdir: %v", err)
	}
}

func TestPutStreamsBodyToPath(t *testing.T) {
	f, c := newFake(t)
	if err := c.Put(context.Background(), "/up/一个 文件.txt", strings.NewReader("hello"), 5); err != nil {
		t.Fatal(err)
	}
	if f.put != "hello" || f.putTo != "%2Fup%2F%E4%B8%80%E4%B8%AA%20%E6%96%87%E4%BB%B6.txt" {
		t.Fatalf("server got %q at %q", f.put, f.putTo)
	}
}

func TestOfflineDownload(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	tools, err := c.OfflineTools(ctx)
	if err != nil || len(tools) != 2 || tools[0] != "aria2" {
		t.Fatalf("tools = %v, %v", tools, err)
	}
	if err := c.AddOfflineDownload(ctx, "/dl", []string{"https://x/y.zip"}, "aria2"); err != nil {
		t.Fatal(err)
	}
	b := f.bodies["/api/fs/add_offline_download"]
	if b["path"] != "/dl" || b["tool"] != "aria2" {
		t.Fatalf("body = %v", b)
	}
}

func TestPing(t *testing.T) {
	_, c := newFake(t)
	if d, err := c.Ping(context.Background()); err != nil || d <= 0 {
		t.Fatalf("Ping = %v, %v", d, err)
	}
	c.BaseURL = "http://127.0.0.1:1"
	if _, err := c.Ping(context.Background()); err == nil {
		t.Fatal("Ping of a closed port succeeded")
	}
}

func TestPaths(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{Clean(""), "/"}, {Clean("a//b/"), "/a/b"}, {Join("/a", "b"), "/a/b"}, {Join("/", "b"), "/b"},
		{Parent("/a/b"), "/a"}, {Parent("/a"), "/"}, {Parent("/"), "/"}, {Base("/a/b"), "b"}, {Base("/"), ""},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
	if s := Segments("/a/b"); len(s) != 2 || s[1] != "b" {
		t.Errorf("Segments = %v", s)
	}
	if Segments("/") != nil {
		t.Error("the root has segments")
	}
}

func TestDirectLink(t *testing.T) {
	c := &Client{BaseURL: "https://x.test/"}
	if got := c.DirectLink("/a b/c.txt", "s=1"); got != "https://x.test/d/a%20b/c.txt?sign=s%3D1" {
		t.Fatalf("DirectLink = %q", got)
	}
}

func TestOfflineTasksAreListedWithRunningFirst(t *testing.T) {
	var asked []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/admin/task/", func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.RequestURI())
		var data any = []any{}
		switch r.URL.Path {
		case "/api/admin/task/offline_download/undone":
			data = []map[string]any{{"id": "a", "name": "download a.iso", "state": 1, "status": "[aria2]: downloading", "progress": 42.5}}
		case "/api/admin/task/offline_download/done":
			data = []map[string]any{{"id": "b", "name": "download b.iso", "state": 7, "error": "boom", "progress": 10}}
		case "/api/admin/task/offline_download_transfer/done":
			data = []map[string]any{{"id": "c", "name": "transfer c.iso", "state": 2, "progress": 100}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success", "data": data})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL}
	got, err := c.OfflineTasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].ID != "a" || got[0].Progress != 42.5 || got[0].Finished() {
		t.Fatalf("tasks = %+v", got)
	}
	var failed, transfer int
	for _, tk := range got {
		if tk.Failed() {
			failed++
		}
		if tk.Transfer {
			transfer++
		}
	}
	if failed != 1 || transfer != 1 {
		t.Fatalf("failed %d, transfer %d in %+v", failed, transfer, got)
	}
	if err := c.OfflineTaskAction(context.Background(), got[2], "retry"); err != nil {
		t.Fatal(err)
	}
	if last := asked[len(asked)-1]; !strings.HasPrefix(last, "POST /api/admin/task/") || !strings.HasSuffix(last, "/retry?tid="+got[2].ID) {
		t.Fatalf("last request = %q", last)
	}
}

func TestAbsoluteRejectsNonHTTPSchemes(t *testing.T) {
	c := &Client{BaseURL: "https://pan.example.com"}
	for in, want := range map[string]string{
		"/d/a.txt":                "https://pan.example.com/d/a.txt",
		"d/a.txt":                 "https://pan.example.com/d/a.txt",
		"https://cdn.example/a":   "https://cdn.example/a",
		"http://cdn.example/a":    "http://cdn.example/a",
		"file:///etc/passwd":      "",
		"javascript:alert(1)":     "",
		"data:text/html,<script>": "",
	} {
		if got := c.Absolute(in); got != want {
			t.Errorf("Absolute(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAbsoluteRewritesLoopbackToTheSiteHost(t *testing.T) {
	c := &Client{BaseURL: "http://10.0.2.2:5244"}
	got := c.Absolute("http://127.0.0.1:5244/p/local/Media/photo.jpg?sign=abc")
	want := "http://10.0.2.2:5244/p/local/Media/photo.jpg?sign=abc"
	if got != want {
		t.Fatalf("Absolute loopback = %q, want %q", got, want)
	}
	keep := &Client{BaseURL: "http://127.0.0.1:5244"}
	same := "http://127.0.0.1:5244/p/a.jpg"
	if got := keep.Absolute(same); got != same {
		t.Fatalf("Absolute on a loopback site = %q, want %q", got, same)
	}
	cdn := "https://cdn.example/a.jpg"
	if got := c.Absolute(cdn); got != cdn {
		t.Fatalf("Absolute CDN = %q, want %q", got, cdn)
	}
}

func TestCheckRedirectStripsAuthOnHTTPSDowngrade(t *testing.T) {
	prevReq, _ := http.NewRequest(http.MethodGet, "https://pan.example.com/d/file", nil)
	prevReq.Header.Set("Authorization", "secret-token")

	downgradeReq, _ := http.NewRequest(http.MethodGet, "http://pan.example.com/d/file", nil)
	downgradeReq.Header.Set("Authorization", "secret-token")
	if err := CheckRedirect(downgradeReq, []*http.Request{prevReq}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := downgradeReq.Header.Get("Authorization"); got != "" {
		t.Fatalf("Authorization leaked on https->http downgrade: %q", got)
	}

	crossHostReq, _ := http.NewRequest(http.MethodGet, "https://cdn.example.com/file", nil)
	crossHostReq.Header.Set("Authorization", "secret-token")
	if err := CheckRedirect(crossHostReq, []*http.Request{prevReq}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := crossHostReq.Header.Get("Authorization"); got != "" {
		t.Fatalf("Authorization leaked on cross-host redirect: %q", got)
	}

	sameHTTPSReq, _ := http.NewRequest(http.MethodGet, "https://pan.example.com/d/other", nil)
	sameHTTPSReq.Header.Set("Authorization", "secret-token")
	if err := CheckRedirect(sameHTTPSReq, []*http.Request{prevReq}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := sameHTTPSReq.Header.Get("Authorization"); got != "secret-token" {
		t.Fatalf("Authorization stripped on same-host https redirect: %q", got)
	}

	fileReq, _ := http.NewRequest(http.MethodGet, "file:///etc/passwd", nil)
	if err := CheckRedirect(fileReq, []*http.Request{prevReq}); err == nil {
		t.Fatal("expected error for non-HTTP redirect scheme")
	}
}

// A call the server refused for its token is sent again once, after the app
// signed in and replaced the token.
func TestCallSignsInAgainAfterTheTokenExpires(t *testing.T) {
	var mu sync.Mutex
	logins := 0
	var seen []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success", "data": map[string]any{"token": "fresh"}})
	})
	mux.HandleFunc("/api/me", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.Header.Get("Authorization") != "fresh" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "token is expired"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success", "data": map[string]any{"id": 1, "username": "alice", "role": 0}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Token: "stale"}
	var rejected []string
	c.SetReauth(func(_ context.Context, tok string) (string, error) {
		mu.Lock()
		logins++
		rejected = append(rejected, tok)
		mu.Unlock()
		return "fresh", nil
	})
	u, err := c.Me(context.Background())
	if err != nil || u.Username != "alice" {
		t.Fatalf("Me = %+v, %v", u, err)
	}
	if logins != 1 {
		t.Fatalf("signed in %d times, want 1", logins)
	}
	if want := []string{"stale"}; !slices.Equal(rejected, want) {
		t.Fatalf("the sign-in was asked for a rejected token %v, want %v", rejected, want)
	}
	if want := []string{"stale", "fresh"}; !slices.Equal(seen, want) {
		t.Fatalf("the requests sent %v, want %v", seen, want)
	}
	if c.CurrentToken() != "fresh" {
		t.Fatalf("CurrentToken = %q after the sign-in", c.CurrentToken())
	}
}

// A sign-in that fails leaves the original refusal in place, and the caller
// is not told the wrong thing.
func TestCallKeepsTheRefusalWhenTheSignInFails(t *testing.T) {
	var mu sync.Mutex
	logins := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/me", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "token is expired"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Token: "stale"}
	c.SetReauth(func(context.Context, string) (string, error) {
		mu.Lock()
		logins++
		mu.Unlock()
		return "", errors.New("wrong password")
	})
	_, err := c.Me(context.Background())
	if !Unauthorized(err) {
		t.Fatalf("Me gave %v, want the server's refusal", err)
	}
	if logins != 1 {
		t.Fatalf("signed in %d times, want 1", logins)
	}
	if c.CurrentToken() != "stale" {
		t.Fatalf("CurrentToken = %q after a failed sign-in", c.CurrentToken())
	}
}

// A 403 for an action the account may not do does not say the token expired:
// signing in again cannot change it, so the client does not.
func TestCallDoesNotSignInForWhatTheAccountMayNotDo(t *testing.T) {
	logins := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/admin/task/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 403, "message": "You are not an admin"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Token: "good"}
	c.SetReauth(func(context.Context, string) (string, error) {
		logins++
		return "fresh", nil
	})
	_, err := c.OfflineTasks(context.Background())
	if err == nil {
		t.Fatal("OfflineTasks succeeded without admin rights")
	}
	if !Unauthorized(err) || TokenExpired(err) {
		t.Fatalf("OfflineTasks gave %v, want a refusal that is not an expired token", err)
	}
	if logins != 0 {
		t.Fatalf("signed in %d times for a 403, want 0", logins)
	}
}

// A request that meets a token another request has already renewed sends
// itself again with it, instead of signing in a second time.
func TestCallUsesTheTokenAnotherRequestRenewed(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	logins := 0
	started := make(chan struct{})
	released := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/api/me", func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("Authorization")
		mu.Lock()
		seen = append(seen, tok)
		mu.Unlock()
		if tok != "fresh" {
			close(started)
			<-released
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "token is expired"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success", "data": map[string]any{"id": 1, "username": "alice"}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Token: "stale"}
	c.SetReauth(func(context.Context, string) (string, error) {
		mu.Lock()
		logins++
		mu.Unlock()
		return "", errors.New("must not sign in")
	})
	done := make(chan error, 1)
	go func() {
		_, err := c.Me(context.Background())
		done <- err
	}()
	<-started
	c.adoptToken("fresh")
	close(released)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if logins != 0 {
		t.Fatalf("signed in %d times, want 0", logins)
	}
	if want := []string{"stale", "fresh"}; !slices.Equal(seen, want) {
		t.Fatalf("the requests sent %v, want %v", seen, want)
	}
}

// An upload reads its body once, so after a sign-in it is sent again from the
// start: the server gets the whole file, not the rest of it.
func TestPutStartsTheBodyOverAfterTheTokenExpires(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	attempt := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success", "data": map[string]any{"token": "fresh"}})
	})
	mux.HandleFunc("/api/fs/put", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		attempt++
		n := attempt
		mu.Unlock()
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "token is expired"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Token: "stale"}
	c.SetReauth(func(context.Context, string) (string, error) { return "fresh", nil })
	body := "hello, world"
	if err := c.Put(context.Background(), "/a.txt", strings.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if want := []string{body, body}; !slices.Equal(bodies, want) {
		t.Fatalf("the server read %q, want %q", bodies, want)
	}
}

// A body that cannot be read again is not sent by the client: the caller,
// which can open the file anew, sends it again.
func TestPutDoesNotRetryAStreamItCannotRewind(t *testing.T) {
	mux := http.NewServeMux()
	puts := 0
	var mu sync.Mutex
	mux.HandleFunc("/api/fs/put", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		puts++
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "token is expired"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Token: "stale"}
	c.SetReauth(func(context.Context, string) (string, error) { return "fresh", nil })
	if err := c.Put(context.Background(), "/a.txt", io.LimitReader(strings.NewReader("body"), 4), 4); !Unauthorized(err) {
		t.Fatalf("Put gave %v, want the refusal", err)
	}
	if puts != 1 {
		t.Fatalf("the upload was sent %d times, want 1", puts)
	}
}
