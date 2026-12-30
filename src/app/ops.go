package app

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo/core"

	"github.com/HW618/openlist-client/src/internal/browse"
	"github.com/HW618/openlist-client/src/internal/openlist"
	"github.com/HW618/openlist-client/src/internal/store"
	"github.com/HW618/openlist-client/src/internal/transfer"
	"github.com/HW618/openlist-client/src/locales"
)

// byParent groups the names of items by the folder they are in.
func byParent(items []browse.Item) map[string][]string {
	m := map[string][]string{}
	for _, it := range items {
		dir := openlist.Parent(it.Path)
		m[dir] = append(m[dir], it.Name)
	}
	return m
}

// refresh reads the folder again. When announce is set, the result is said
// only after the read finishes, so a failed refresh is not called a success.
func (a *App) refresh(announce bool) {
	a.refreshToast = announce
	a.listing.Refetch()
}

func validEntryName(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

func cleanUploadName(name string) string {
	name = strings.TrimSpace(strings.NewReplacer("/", "_", "\\", "_", "\x00", "_").Replace(name))
	if name == "" || name == "." || name == ".." {
		return "upload"
	}
	return name
}

// changed runs after a call that changes files: it closes the panel, reads
// the folder again and says what happened.
func (a *App) changed(msg string, done func(error)) func(struct{}, error) {
	return func(_ struct{}, err error) {
		if done != nil {
			done(err)
		}
		if err != nil {
			a.fail(err)
			return
		}
		a.cx.Batch(func() {
			a.closeSheet()
			a.endSelect()
		})
		a.listing.Refetch()
		if msg != "" {
			a.toast(msg)
		}
	}
}

func (a *App) mkdir(name string, done func(error)) {
	c := a.client()
	if c == nil {
		if done != nil {
			done(errors.New("no site selected"))
		}
		return
	}
	name = strings.TrimSpace(name)
	if !validEntryName(name) {
		err := errors.New(locales.FolderNameError(a.cx))
		if done != nil {
			done(err)
		}
		a.toast(locales.ToastError(a.cx, err.Error()))
		return
	}
	full := openlist.Join(a.path.GetUntracked(), name)
	goPost(a.cx, func(ctx context.Context) (struct{}, error) { return struct{}{}, c.Mkdir(ctx, full) },
		a.changed(locales.ToastFolderCreated(a.cx, name), done))
}

// newFile creates a text file with body.
func (a *App) newFile(name, body string, done func(error)) {
	c := a.client()
	if c == nil {
		if done != nil {
			done(errors.New("no site selected"))
		}
		return
	}
	name = strings.TrimSpace(name)
	if !validEntryName(name) {
		err := errors.New(locales.FileNameError(a.cx))
		if done != nil {
			done(err)
		}
		a.toast(locales.ToastError(a.cx, err.Error()))
		return
	}
	full := openlist.Join(a.path.GetUntracked(), name)
	goPost(a.cx, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, c.Put(ctx, full, strings.NewReader(body), int64(len(body)))
	}, a.changed(locales.ToastFileCreated(a.cx, name), done))
}

func (a *App) rename(it browse.Item, name string, done func(error)) {
	c := a.client()
	if c == nil {
		if done != nil {
			done(errors.New("no site selected"))
		}
		return
	}
	name = strings.TrimSpace(name)
	if !validEntryName(name) {
		err := errors.New(locales.RenameError(a.cx))
		if done != nil {
			done(err)
		}
		a.toast(locales.ToastError(a.cx, err.Error()))
		return
	}
	goPost(a.cx, func(ctx context.Context) (struct{}, error) { return struct{}{}, c.Rename(ctx, it.Path, name) },
		a.changed(locales.ToastRenamed(a.cx), done))
}

// remove deletes items, skipping storage roots.
func (a *App) remove(items []browse.Item, done func(error)) {
	c := a.client()
	if c == nil {
		if done != nil {
			done(errors.New("no site selected"))
		}
		return
	}
	var ok []browse.Item
	for _, it := range items {
		if !browse.IsMount(it) {
			ok = append(ok, it)
		}
	}
	if len(ok) == 0 {
		if done != nil {
			done(nil)
		}
		a.closeSheet()
		a.toast(locales.ToastMountNoDelete(a.cx))
		return
	}
	groups := byParent(ok)
	type removeRes struct {
		partial bool
	}
	goPost(a.cx, func(ctx context.Context) (removeRes, error) {
		applied := false
		for dir, names := range groups {
			if err := c.Remove(ctx, dir, names); err != nil {
				return removeRes{partial: applied}, err
			}
			applied = true
		}
		return removeRes{}, nil
	}, func(res removeRes, err error) {
		if err != nil && res.partial {
			a.listing.Refetch()
		}
		a.changed(locales.ToastDeleted(a.cx, len(ok)), done)(struct{}{}, err)
	})
}

// move puts items into dst, skipping storage roots, items already in dst, and
// folders that would move into themselves or their descendants.
func (a *App) move(items []browse.Item, dst string, done func(error)) {
	c := a.client()
	if c == nil {
		if done != nil {
			done(errors.New("no site selected"))
		}
		return
	}
	dst = openlist.Clean(dst)
	var ok []browse.Item
	onlyMounts := len(items) > 0
	for _, it := range items {
		if !browse.IsMount(it) {
			onlyMounts = false
		}
		if browse.IsMount(it) || openlist.Parent(it.Path) == dst {
			continue
		}
		if it.IsDir && (dst == it.Path || strings.HasPrefix(dst, it.Path+"/")) {
			continue
		}
		ok = append(ok, it)
	}
	if len(ok) == 0 {
		if done != nil {
			done(nil)
		}
		a.closeSheet()
		if onlyMounts {
			a.toast(locales.ToastMountNoMove(a.cx))
		}
		return
	}
	groups := byParent(ok)
	targetName := openlist.Base(dst)
	if targetName == "" {
		targetName = "/"
	}
	type moveRes struct {
		partial bool
	}
	goPost(a.cx, func(ctx context.Context) (moveRes, error) {
		applied := false
		for dir, names := range groups {
			if err := c.Move(ctx, dir, dst, names); err != nil {
				return moveRes{partial: applied}, err
			}
			applied = true
		}
		return moveRes{}, nil
	}, func(res moveRes, err error) {
		if err != nil && res.partial {
			a.listing.Refetch()
		}
		a.changed(locales.ToastMoved(a.cx, len(ok), targetName), done)(struct{}{}, err)
	})
}

// copyLinks puts the direct links of the files among items on the clipboard.
func (a *App) copyLinks(items []browse.Item) {
	c := a.client()
	if c == nil {
		return
	}
	var links []string
	for _, it := range items {
		if !it.IsDir {
			links = append(links, c.DirectLink(it.Path, it.Sign))
		}
	}
	if len(links) == 0 {
		a.toast(locales.ToastFoldersNoDownload(a.cx))
		return
	}
	a.cx.SetClipboard(strings.Join(links, "\n"))
	if len(links) == 1 && len(items) == 1 {
		a.toast(locales.ToastLinkCopied(a.cx, items[0].Name))
		return
	}
	a.toast(locales.ToastLinksCopied(a.cx, len(links)))
}

// download queues the files among items for this device.
func (a *App) download(items []browse.Item) {
	s, ok := a.site()
	if !ok {
		return
	}
	dir := a.downloadDir(s)
	if asksEachDownload(s) {
		dir = ""
	}
	n := 0
	for _, it := range items {
		if it.IsDir {
			continue
		}
		a.engine.Add(transfer.Task{Name: it.Name, Direction: transfer.Download, SiteID: s.ID, SiteName: s.Name,
			RemotePath: it.Path, LocalPath: dir, Total: it.Size})
		n++
	}
	if n == 0 {
		a.toast(locales.ToastFoldersNoDownload(a.cx))
		return
	}
	a.endSelect()
	a.toast(locales.ToastDownloadQueued(a.cx, n))
	a.ensureNotifyPermissionForTransfer()
}

// pickAndUpload asks for files on this device and queues them for the folder
// the Files page shows.
func (a *App) pickAndUpload() {
	s, ok := a.site()
	if !ok {
		a.toast(locales.ToastNoSite(a.cx))
		return
	}
	dest := a.path.GetUntracked()
	a.cx.PickFiles(core.PickFilesOptions{Multiple: true, Title: locales.UploadTitle(a.cx)}, func(files []core.File, err error) {
		if err != nil {
			a.fail(err)
			return
		}
		if len(files) == 0 {
			return
		}
		for _, f := range files {
			key := f.Path
			if key == "" {
				key = "mem:" + store.NewID()
			}
			a.uploadMu.Lock()
			a.uploadFile[key] = f
			a.uploadMu.Unlock()
			name := cleanUploadName(f.Name)
			a.engine.Add(transfer.Task{Name: name, Direction: transfer.Upload, SiteID: s.ID, SiteName: s.Name,
				RemotePath: openlist.Join(dest, name), LocalPath: key, Total: f.Size})
		}
		a.closeSheet()
		a.toast(locales.ToastUploadQueued(a.cx, len(files)))
		a.ensureNotifyPermissionForTransfer()
	})
}

// releaseUploads lets go of the files picked for uploads that are over: done,
// or taken off the list. A file the platform copied into the app for the
// upload is deleted with it. Those that are to run, run again or be retried
// are kept. It is for the engine's goroutine.
func (a *App) releaseUploads(snap []transfer.Task) {
	live := map[string]bool{}
	var done []string
	for _, t := range snap {
		if t.Direction != transfer.Upload || t.LocalPath == "" {
			continue
		}
		if t.Status == transfer.Done {
			done = append(done, t.LocalPath)
			continue
		}
		live[t.LocalPath] = true
		a.uploadSeen[t.LocalPath] = true
	}
	// A file queued twice may have one of them still to go.
	over := map[string]bool{}
	for _, k := range done {
		if !live[k] {
			over[k] = true
		}
	}
	for k := range a.uploadSeen {
		if !live[k] {
			over[k] = true
			delete(a.uploadSeen, k)
		}
	}
	if len(over) == 0 {
		return
	}
	a.uploadMu.Lock()
	var temp []string
	for k := range over {
		if f, ok := a.uploadFile[k]; ok {
			delete(a.uploadFile, k)
			if f.Temporary && f.Path != "" {
				temp = append(temp, f.Path)
			}
		}
	}
	a.uploadMu.Unlock()
	if len(temp) > 0 {
		go func() {
			for _, p := range temp {
				_ = os.Remove(p)
			}
		}()
	}
}

// openLocal opens the source of an upload.
func (a *App) openLocal(key string) (io.ReadCloser, int64, error) {
	a.uploadMu.Lock()
	f, ok := a.uploadFile[key]
	a.uploadMu.Unlock()
	if ok {
		r, err := f.Open()
		return r, f.Size, err
	}
	if strings.HasPrefix(key, "mem:") {
		return nil, 0, errors.New("upload source is no longer available after restart")
	}
	file, err := os.Open(key)
	if err != nil {
		return nil, 0, err
	}
	st, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, 0, err
	}
	return file, st.Size(), nil
}

// addOffline queues links for the server to download into dir.
func (a *App) addOffline(urls []string, tool, dir string) {
	c := a.client()
	s, ok := a.site()
	if c == nil || !ok {
		return
	}
	goPost(a.cx, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, c.AddOfflineDownload(ctx, dir, urls, openlist.OfflineTool(tool))
	}, func(_ struct{}, err error) {
		if err != nil {
			a.fail(err)
			return
		}
		a.updateSite(s.ID, func(st *store.Site) { st.Settings.PushRecent(dir) })
		a.cx.Batch(func() {
			a.offlineURLs.Set("")
			a.closeSheet()
		})
		a.toast(locales.ToastOfflineAdded(a.cx, dir))
		a.pollOffline()
	})
}

// testSite signs in to a site as the app does, with the token it has, and
// finds out who the site takes the app for: that is what makes a site usable,
// not that its address answers.
func (a *App) testSite(s store.Site) {
	set := func(st siteStatus) {
		m := maps_status_clone(a.status.GetUntracked())
		m[s.ID] = st
		a.status.Set(m)
	}
	set(siteStatus{Checking: true})
	type result struct {
		user  openlist.User
		took  time.Duration
		guest bool
	}
	goPost(a.cx, func(ctx context.Context) (result, error) {
		if a.readyCh != nil {
			select {
			case <-a.readyCh:
			case <-ctx.Done():
				return result{}, ctx.Err()
			}
		}
		c := a.clientFor(s)
		ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		t0 := time.Now()
		u, err := c.Me(ctx)
		return result{u, time.Since(t0), c.CurrentToken() == ""}, err
	}, func(r result, err error) {
		st := siteStatus{Latency: r.took, User: r.user.Username, Role: r.user.Role}
		name := s.Name
		lat := browse.Latency(r.took)
		switch {
		case err == nil && r.user.Disabled:
			st.Auth = authDisabled
			a.toast(locales.ToastSiteDisabled(a.cx, name, r.user.Username))
		case err == nil && (r.user.Role == openlist.RoleGuest || r.guest):
			st.Auth = authGuest
			a.toast(locales.ToastSiteGuest(a.cx, name, lat))
		case err == nil:
			st.Auth = authOK
			a.toast(locales.ToastSiteAuthOk(a.cx, name, r.user.Username, lat))
		case openlist.Unauthorized(err):
			// A sign-in the app made by itself has already said how it went;
			// the site is not simply asking for a login. The failure is
			// remembered for a while, so testing the site again right after
			// it does not call it a plain sign-in prompt.
			if _, failed := a.reloginFailure(s.ID); failed || a.status.GetUntracked()[s.ID].Auth == authReloginFailed {
				st.Auth = authReloginFailed
				break
			}
			st.Auth = authNeedLogin
			a.toast(locales.ToastSiteNeedLogin(a.cx, name))
		default:
			st = siteStatus{Failed: true, Err: a.errText(err)}
			a.toast(locales.ToastSiteFailReason(a.cx, name, st.Err))
		}
		if err == nil {
			st.RoleKnown = true
		}
		set(st)
	})
}

func maps_status_clone(m map[string]siteStatus) map[string]siteStatus {
	out := make(map[string]siteStatus, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// addSite saves a site, signing in when an account is given, and makes it the
// current one. The account is kept beside the token, so the app can sign in
// again by itself when the token expires.
func (a *App) addSite(name, rawURL, token, user, pass string, done func(error)) {
	u, err := store.NormalizeURL(rawURL)
	if err != nil {
		done(err)
		return
	}
	finish := func(tok string, account *store.Account) {
		id := store.NewID()
		if tok != "" {
			_ = a.secrets.Set(id, tok)
			a.logins.Update(func(n int) int { return n + 1 })
		}
		if account != nil && a.accounts != nil {
			_ = a.accounts.SetLogin(id, *account)
		}
		site := store.Site{ID: id, Name: strings.TrimSpace(name), URL: u}
		a.cx.Batch(func() {
			a.saveSites(append(append([]store.Site(nil), a.sites.GetUntracked()...), site))
			a.switchSite(id)
			a.closeSheet()
		})
		a.toast(locales.ToastSiteConnected(a.cx, site.Name))
		done(nil)
	}
	token, user = strings.TrimSpace(token), strings.TrimSpace(user)
	if token != "" || user == "" {
		finish(token, nil)
		return
	}
	account := store.Account{User: user, Pass: pass}
	c := &openlist.Client{BaseURL: u, HTTP: loginHTTP}
	goPost(a.cx, func(ctx context.Context) (string, error) { return c.Login(ctx, user, pass) },
		func(tok string, err error) {
			if err != nil {
				done(err)
				return
			}
			finish(tok, &account)
		})
}

// signedIn reports whether the app keeps a login for a site.
func (a *App) signedIn(id string) bool {
	a.logins.Get()
	tok, ok := a.secrets.Get(id)
	return ok && tok != ""
}

// signOut deletes the login kept for a site: its token and the account the
// app would otherwise sign in with. It is the only thing that does, short of
// removing the site: a token that stops working, a restart and a closed app
// leave it where it is.
func (a *App) signOut(s store.Site) {
	_ = a.secrets.Remove(s.ID)
	if a.accounts != nil {
		_ = a.accounts.RemoveLogin(s.ID)
	}
	a.forgetRelogin(s.ID)
	a.cx.Batch(func() {
		a.logins.Update(func(n int) int { return n + 1 })
		m := maps_status_clone(a.status.GetUntracked())
		delete(m, s.ID)
		a.status.Set(m)
	})
	a.syncClients()
	a.forgetSiteCache(s.URL)
	if a.siteID.GetUntracked() == s.ID {
		a.listing.Refetch()
	}
	a.toast(locales.ToastSignedOut(a.cx, s.Name))
}

// signIn gets a token for the current site with an account, and keeps the
// account for signing in again when the token expires.
func (a *App) signIn(user, pass string, done func(error)) {
	s, ok := a.site()
	if !ok {
		if done != nil {
			done(errors.New(locales.ToastNoSite(a.cx)))
		}
		return
	}
	c := &openlist.Client{BaseURL: s.URL, HTTP: loginHTTP}
	user = strings.TrimSpace(user)
	account := store.Account{User: user, Pass: pass}
	goPost(a.cx, func(ctx context.Context) (string, error) {
		tok, err := c.Login(ctx, user, pass)
		if err == nil && tok == "" {
			return "", errors.New("server returned an empty token")
		}
		return tok, err
	},
		func(tok string, err error) {
			if err != nil {
				if done != nil {
					done(err)
				}
				return
			}
			_ = a.secrets.Set(s.ID, tok)
			if a.accounts != nil {
				_ = a.accounts.SetLogin(s.ID, account)
			}
			a.forgetRelogin(s.ID)
			a.cx.Batch(func() {
				// A sign-in the user made settles what the last test said of
				// the site, including an automatic sign-in that failed.
				m := maps_status_clone(a.status.GetUntracked())
				delete(m, s.ID)
				a.status.Set(m)
				a.logins.Update(func(n int) int { return n + 1 })
				a.syncClients()
				a.closeSheet()
			})
			a.listing.Refetch()
			if a.tab.GetUntracked() == tabTransfers || a.prefs.GetUntracked().NotifyMaster() {
				a.pollOffline()
			}
			a.toast(locales.ToastSignedIn(a.cx))
			if done != nil {
				done(nil)
			}
		})
}

// reloginTimeout bounds signing in again by itself.
const reloginTimeout = 20 * time.Second

// reloginReuse is how long a token a sign-in just returned is used for the
// requests that meet the old one, and how long a token the site refuses right
// after issuing it stops the app from signing in again: a wave of refused
// requests shares one sign-in instead of making one each.
const reloginReuse = 5 * time.Second

// reloginBackoff is how long a failed sign-in is left alone, so a site that
// says the password is wrong, or limits sign-ins, is not tried on every
// request.
const reloginBackoff = 30 * time.Second

// errNoSavedLogin says the app keeps no account for a site, so a rejected
// token means the user has to sign in.
var errNoSavedLogin = errors.New("no saved login")

// errTokenRefused says the site refused the token its own sign-in just
// returned, which signing in again cannot mend, as when several servers behind
// one address do not share their tokens.
var errTokenRefused = errors.New("the site refused the token it issued")

// reloginCall is a sign-in in flight that asks for a site, which every other
// request that meets the same expired token waits for.
type reloginCall struct {
	done  chan struct{}
	token string
	err   error
}

// reloginRecord is how a sign-in by itself went.
type reloginRecord struct {
	at    time.Time
	token string // the token it returned, when it worked
	err   error  // why it failed
}

// forgetRelogin drops what the last sign-in by itself said of a site, as a
// sign-in the user made settles it, and a new one may be tried at once.
func (a *App) forgetRelogin(id string) {
	a.reloginMu.Lock()
	delete(a.reloginLast, id)
	a.reloginMu.Unlock()
}

// reloginFailure says why the last sign-in by itself failed, while that answer
// still stands and the app is not trying again.
func (a *App) reloginFailure(id string) (error, bool) {
	a.reloginMu.Lock()
	defer a.reloginMu.Unlock()
	last, ok := a.reloginLast[id]
	if !ok || last.err == nil || time.Since(last.at) >= reloginBackoff {
		return nil, false
	}
	return last.err, true
}

// relogin signs in to a site with the account kept for it, once for all the
// requests that ask at the same time, and returns the new token. rejected is
// the token the request that asks used. It runs off the engine's goroutine,
// inside a request that met an expired token.
func (a *App) relogin(ctx context.Context, s store.Site, rejected string) (string, error) {
	acct, ok := a.savedLogin(s.ID)
	if !ok {
		return "", errNoSavedLogin
	}

	a.reloginMu.Lock()
	if call := a.relogins[s.ID]; call != nil {
		a.reloginMu.Unlock()
		select {
		case <-call.done:
			return call.token, call.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if last, ok := a.reloginLast[s.ID]; ok {
		since := time.Since(last.at)
		if last.err != nil && since < reloginBackoff {
			a.reloginMu.Unlock()
			return "", last.err
		}
		if last.err == nil && last.token != "" && since < reloginReuse {
			// A sign-in just returned this token. A request that still has
			// the old one uses it; one the site refuses with it cannot be
			// mended by signing in again.
			tok := last.token
			a.reloginMu.Unlock()
			if rejected == tok {
				return "", errTokenRefused
			}
			return tok, nil
		}
	}
	// Another request may have signed in while this one was in flight or
	// before it asked: use the token kept for the site rather than signing in
	// for a second time.
	if tok, ok := a.secrets.Get(s.ID); ok && tok != "" && tok != rejected {
		a.reloginMu.Unlock()
		return tok, nil
	}
	call := &reloginCall{done: make(chan struct{})}
	a.relogins[s.ID] = call
	a.reloginMu.Unlock()

	a.cx.Post(func() {
		m := maps_status_clone(a.status.GetUntracked())
		st := m[s.ID]
		st.Auth = authRelogin
		m[s.ID] = st
		a.status.Set(m)
	})

	// The request that met the expired token may be cancelled as the screen
	// moves on; the sign-in still finishes, so the next request finds the
	// token renewed.
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reloginTimeout)
	defer cancel()
	login := &openlist.Client{BaseURL: s.URL, HTTP: loginHTTP}
	tok, err := login.Login(lctx, acct.User, acct.Pass)
	if err == nil && tok == "" {
		err = errors.New("server returned an empty token")
	}

	var st siteStatus
	if err == nil {
		_ = a.secrets.Set(s.ID, tok)
		c := a.clientFor(s)
		a.mu.Lock()
		a.clients[s.ID] = c
		a.mu.Unlock()
		fresh := &openlist.Client{BaseURL: s.URL, Token: tok, HTTP: apiHTTP}
		t0 := time.Now()
		if u, uerr := fresh.Me(lctx); uerr == nil {
			st = siteStatus{Latency: time.Since(t0), User: u.Username, Role: u.Role, Auth: authOK, RoleKnown: true}
			if u.Disabled {
				st.Auth = authDisabled
			}
		}
	}

	call.token, call.err = tok, err
	a.reloginMu.Lock()
	delete(a.relogins, s.ID)
	a.reloginLast[s.ID] = reloginRecord{at: time.Now(), token: tok, err: err}
	a.reloginMu.Unlock()
	close(call.done)

	a.cx.Post(func() {
		m := maps_status_clone(a.status.GetUntracked())
		if err != nil {
			st := m[s.ID]
			st.Auth = authReloginFailed
			m[s.ID] = st
			a.status.Set(m)
			a.toast(locales.ToastReloginFailed(a.cx, s.Name))
			return
		}
		if st.Auth == authUnknown {
			delete(m, s.ID)
		} else {
			m[s.ID] = st
		}
		a.status.Set(m)
		a.toast(locales.ToastReloginDone(a.cx, s.Name))
		a.listing.Refetch()
	})
	return tok, err
}
