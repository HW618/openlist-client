package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/mobile"
	"github.com/nsgo-dev/nsgo/nsgotest"

	"github.com/HW618/openlist-client/src/internal/store"
)

// fakeDataSync stands in for Android's dataSync foreground service.
type fakeDataSync struct {
	mu      sync.Mutex
	started []mobile.DataSyncOptions
	updates []mobile.DataSyncNotification
	stopped int
	timeout func()
}

func (f *fakeDataSync) Update(n mobile.DataSyncNotification) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, n)
}

func (f *fakeDataSync) Stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped++
}

func (f *fakeDataSync) counts() (started, stopped int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started), f.stopped
}

func (f *fakeDataSync) first() mobile.DataSyncNotification {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.started) == 0 {
		return mobile.DataSyncNotification{}
	}
	return f.started[0].Notification
}

func (f *fakeDataSync) fireTimeout() {
	f.mu.Lock()
	fn := f.timeout
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// withAndroidDataSync runs the Android progress path against a fake service.
func withAndroidDataSync(t *testing.T, supported bool, startErr error) *fakeDataSync {
	t.Helper()
	prevAndroid, prevSupported, prevStart := isAndroidProgressNotify, dataSyncSupported, startDataSync
	f := &fakeDataSync{}
	isAndroidProgressNotify = func() bool { return true }
	dataSyncSupported = func() bool { return supported }
	startDataSync = func(opts mobile.DataSyncOptions) (dataSyncSession, error) {
		if startErr != nil {
			return nil, startErr
		}
		f.mu.Lock()
		f.started = append(f.started, opts)
		f.timeout = opts.OnTimeout
		f.mu.Unlock()
		return f, nil
	}
	t.Cleanup(func() {
		isAndroidProgressNotify, dataSyncSupported, startDataSync = prevAndroid, prevSupported, prevStart
	})
	return f
}

// heldDownload starts a server that sends half of movie.bin and waits.
func heldDownload(t *testing.T) (url string, half <-chan struct{}, finish func()) {
	t.Helper()
	halfCh := make(chan struct{})
	finishCh := make(chan struct{})
	var once sync.Once
	var finishOnce sync.Once
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success", "data": data})
	}
	mux.HandleFunc("/api/fs/list", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{
			"content":  []map[string]any{{"name": "movie.bin", "size": 1000, "is_dir": false}},
			"total":    1,
			"provider": "Local",
		})
	})
	mux.HandleFunc("/api/fs/get", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"name": "movie.bin", "size": 1000, "is_dir": false, "raw_url": "http://" + r.Host + "/d/movie.bin"})
	})
	mux.HandleFunc("/d/movie.bin", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write(make([]byte, 500))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		once.Do(func() { close(halfCh) })
		<-finishCh
		_, _ = w.Write(make([]byte, 500))
	})
	srv := httptest.NewServer(cors(mux))
	t.Cleanup(func() {
		finishOnce.Do(func() { close(finishCh) })
		srv.Close()
	})
	return srv.URL, halfCh, func() { finishOnce.Do(func() { close(finishCh) }) }
}

// downloadMovie opens the app on the held download and starts it.
func downloadMovie(t *testing.T, url, dir string) *nsgotest.App {
	t.Helper()
	prefs, _ := json.Marshal(map[string]any{"version": 1, "value": store.Prefs{
		View: store.ViewList, Sort: store.SortName,
		Notifications: store.NotifyPrefs{Set: true, Master: true, Asked: true, Requested: true},
	}})
	sites, _ := json.Marshal(map[string]any{"version": 1, "value": []store.Site{
		{ID: "s1", Name: "Home", URL: url, Settings: store.SiteSettings{LocalDir: dir}},
	}})
	app := start(t,
		nsgotest.LiveActivities(true),
		nsgotest.Storage(map[string]string{
			"sites": string(sites), "currentSite": `{"version":1,"value":"s1"}`, "prefs": string(prefs),
		}),
	)
	app.NotificationPermission = core.NotificationsGranted
	app.WaitFor("id:file-movie.bin", 2*time.Second)
	app.LongPress("id:file-movie.bin")
	app.Press("id:batch-download")
	return app
}

func TestAndroidStartsDataSyncAndStopsItWhenTransfersEnd(t *testing.T) {
	fake := withAndroidDataSync(t, true, nil)
	url, half, finish := heldDownload(t)
	app := downloadMovie(t, url, t.TempDir())

	<-half
	app.WaitUntil(3*time.Second, func() bool {
		started, _ := fake.counts()
		return started == 1 && strings.Contains(fake.first().Title, "movie.bin")
	})
	for _, n := range app.Notifications {
		if n.ID == notifyProgressID {
			t.Fatalf("dataSync should own the progress notification, got %+v", n)
		}
	}

	finish()
	app.WaitUntil(5*time.Second, func() bool {
		_, stopped := fake.counts()
		return stopped == 1
	})
}

func TestAndroidFallsBackToNotificationWhenDataSyncIsUnavailable(t *testing.T) {
	fake := withAndroidDataSync(t, true, mobile.ErrDataSyncUnavailable)
	url, half, finish := heldDownload(t)
	app := downloadMovie(t, url, t.TempDir())

	<-half
	app.WaitUntil(3*time.Second, func() bool {
		count := 0
		for _, n := range app.Notifications {
			if n.ID == notifyProgressID && n.Silent && strings.Contains(n.Title, "movie.bin") {
				count++
			}
		}
		return count == 1
	})
	if started, _ := fake.counts(); started != 0 {
		t.Fatalf("StartDataSync was called %d times after it failed", started)
	}
	finish()
	app.WaitUntil(5*time.Second, func() bool {
		hasProg := false
		hasDone := false
		for _, n := range app.Notifications {
			if n.ID == notifyProgressID {
				hasProg = true
			}
			if strings.HasPrefix(n.ID, notifyItemPrefix) && strings.Contains(n.Title, "movie.bin") {
				hasDone = true
			}
		}
		return !hasProg && hasDone
	})
}

func TestAndroidDataSyncTimeoutPausesTransfers(t *testing.T) {
	fake := withAndroidDataSync(t, true, nil)
	url, half, finish := heldDownload(t)
	app := downloadMovie(t, url, t.TempDir())

	<-half
	app.WaitUntil(3*time.Second, func() bool {
		started, _ := fake.counts()
		return started == 1
	})
	fake.fireTimeout()
	app.WaitUntil(5*time.Second, func() bool {
		_, stopped := fake.counts()
		return stopped == 1
	})
	app.Press("id:tab-transfers")
	app.WaitFor("text:Paused", 3*time.Second)
	finish()
}
