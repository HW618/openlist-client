package app

import (
	"context"
	"path"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/ui"

	"github.com/HW618/openlist-client/src/internal/openlist"
	"github.com/HW618/openlist-client/src/locales"
	"github.com/HW618/openlist-client/src/theme"
)

// offlineEvery is how often the server is asked about offline tasks while the
// Transfers tab is open.
const offlineEvery = 3 * time.Second

// offlineState is what the Transfers tab knows of the offline downloads of the
// current site.
type offlineState struct {
	// SiteID is the site the tasks are from.
	SiteID string
	Tasks  []openlist.OfflineTask
	// Err is why they could not be read; Admin says it was for lack of rights.
	Err   string
	Admin bool
	// Loaded is whether the server answered at least once.
	Loaded bool
}

// selectTab shows a tab, and starts reading offline tasks on the Transfers one.
func (a *App) selectTab(i int) {
	prev := a.tab.GetUntracked()
	a.tab.Set(i)
	if i == tabFiles && prev != tabFiles && a.listEpoch != nil {
		a.listEpoch.Update(func(n int) int { return n + 1 })
	}
	if i == tabTransfers || a.prefs.GetUntracked().NotifyMaster() {
		a.pollOffline()
	}
}

// pollOffline reads the tasks now and again every few seconds while the
// Transfers tab is shown, while notifications are on so completions notify,
// or while a task is still unfinished so the folder listing can update.
func (a *App) pollOffline() {
	a.refreshOffline()
	if a.polling {
		return
	}
	a.polling = true
	var tick func()
	tick = func() {
		onTransfers := a.tab.GetUntracked() == tabTransfers
		wantNotify := a.prefs.GetUntracked().NotifyMaster()
		curID := a.siteID.GetUntracked()
		st := a.offline.GetUntracked()
		unfinished := false
		if st.SiteID == curID {
			for _, t := range st.Tasks {
				if !t.Finished() {
					unfinished = true
					break
				}
			}
		}
		// The task list is for admins: an account refused it once is not
		// asked again by itself; the Transfers page's refresh asks again.
		adminBlocked := st.SiteID == curID && st.Admin
		if (!onTransfers && !wantNotify && !unfinished) || curID == "" || adminBlocked {
			a.polling = false
			return
		}
		a.refreshOffline()
		a.cx.AfterFunc(offlineEvery, tick)
	}
	a.cx.AfterFunc(offlineEvery, tick)
}

// offlineRead is what reading the offline tasks found.
type offlineRead struct {
	Tasks []openlist.OfflineTask
	// Role is the account's role, when the app had to ask for it.
	Role    int
	RoleSet bool
	// Queried says the task list itself was asked for, so that a refusal of
	// it, and only of it, says the account is no admin.
	Queried bool
}

// refreshOffline reads the offline tasks of the current site, unless the
// account is known to be no admin.
func (a *App) refreshOffline() { a.readOffline(false) }

// recheckOffline asks the site who the account is before reading the tasks,
// for the refresh button: the role may have changed on the server.
func (a *App) recheckOffline() { a.readOffline(true) }

func (a *App) readOffline(recheck bool) {
	if !a.ready.GetUntracked() {
		return
	}
	s, ok := a.site()
	c := a.client()
	if !ok || c == nil {
		a.offline.Set(offlineState{})
		return
	}
	if a.offlineBusy {
		return
	}
	// The task list is for admins: an account the app knows is no admin is
	// not asked for it at all, and the Transfers page says why.
	known, role := false, 0
	if st, ok := a.status.GetUntracked()[s.ID]; ok && st.RoleKnown {
		known, role = true, st.Role
	}
	if !recheck && known && role != openlist.RoleAdmin {
		a.offline.Set(offlineState{SiteID: s.ID, Admin: true})
		return
	}
	a.offlineBusy = true
	goPost(a.cx, func(ctx context.Context) (offlineRead, error) {
		var out offlineRead
		if !known || recheck {
			u, err := c.Me(ctx)
			if err != nil {
				return offlineRead{}, err
			}
			out.Role, out.RoleSet = u.Role, true
			if u.Role != openlist.RoleAdmin {
				return out, nil
			}
		}
		out.Queried = true
		tasks, err := c.OfflineTasks(ctx)
		out.Tasks = tasks
		return out, err
	}, func(r offlineRead, err error) {
		a.offlineBusy = false
		cur, now := a.site()
		if !now || cur.ID != s.ID {
			return
		}
		if r.RoleSet {
			m := maps_status_clone(a.status.GetUntracked())
			st := m[s.ID]
			st.Role, st.RoleKnown = r.Role, true
			m[s.ID] = st
			a.status.Set(m)
		}
		prev := a.offline.GetUntracked()
		prevLoaded := prev.Loaded && prev.SiteID == s.ID && !prev.Admin
		st := offlineState{SiteID: s.ID, Tasks: r.Tasks, Loaded: true}
		switch {
		case err != nil:
			st.Tasks = nil
			st.Err = a.errText(err)
			st.Admin = r.Queried && openlist.Unauthorized(err)
			if prev.SiteID == s.ID && !st.Admin {
				st.Tasks = prev.Tasks
			}
		case r.RoleSet && r.Role != openlist.RoleAdmin:
			// Nothing to read: the task list belongs to admins.
			st.Tasks = nil
			st.Admin = true
		}
		a.offline.Set(st)
		if err == nil && st.Loaded && !st.Admin {
			a.notifyOfflineOutcomes(s.ID, st.Tasks, prevLoaded)
		}
		if recheck && r.RoleSet && r.Role == openlist.RoleAdmin && a.tab.GetUntracked() == tabTransfers {
			// The account is an admin after all: read again and keep asking.
			a.pollOffline()
		}
	})
}

// offlineAction cancels, retries or deletes a task on the server.
func (a *App) offlineAction(t openlist.OfflineTask, action string) {
	c := a.client()
	if c == nil {
		return
	}
	goPost(a.cx, func(ctx context.Context) (struct{}, error) { return struct{}{}, c.OfflineTaskAction(ctx, t, action) },
		func(_ struct{}, err error) {
			if err != nil {
				a.fail(err)
			}
			a.refreshOffline()
		})
}

// offlineHasDone reports whether the server holds a task that is finished.
func (a *App) offlineHasDone() bool {
	for _, t := range a.offline.Get().Tasks {
		if t.Finished() {
			return true
		}
	}
	return false
}

// clearOfflineDone has the server forget the finished offline tasks.
func (a *App) clearOfflineDone() {
	c := a.client()
	if c == nil {
		return
	}
	if !a.offlineHasDone() {
		a.toast(locales.ToastNoDone(a.cx))
		return
	}
	goPost(a.cx, func(ctx context.Context) (struct{}, error) { return struct{}{}, c.ClearOfflineDone(ctx) },
		func(_ struct{}, err error) {
			if err != nil {
				a.fail(err)
			} else {
				a.toast(locales.ToastOfflineCleared(a.cx))
			}
			a.refreshOffline()
		})
}

// offlineMatches reports whether a task belongs under a filter.
func offlineMatches(filter string, t openlist.OfflineTask) bool {
	switch filter {
	case "active":
		return !t.Finished()
	case "done":
		return t.State == openlist.TaskSucceeded
	case "failed":
		return t.Failed()
	}
	return true
}

// offlineShown is the tasks the filter lets through.
func (a *App) offlineShown() []openlist.OfflineTask {
	st := a.offline.Get()
	f := a.filter.Get()
	var out []openlist.OfflineTask
	for _, t := range st.Tasks {
		if offlineMatches(f, t) {
			out = append(out, t)
		}
	}
	return out
}

// offlineSection is the offline downloads of the site, under the transfers.
func (a *App) offlineSection(cx *core.Scope) core.Node {
	th := theme.Of(cx)
	notice := core.Show{When: func() bool { st := a.offline.Get(); return st.Admin || st.Err != "" }, Then: func(cx *core.Scope) core.Node {
		return core.View{Style: core.Style{Padding: core.All(12), BorderWidth: 1, CornerRadius: theme.RadiusMD}, StyleFunc: cardStyle(cx, theme.RadiusMD),
			TestID: "offline-notice",
			Children: []core.Node{core.Text{ContentFunc: func() string {
				st := a.offline.Get()
				if st.Admin {
					return locales.OfflineNeedAdmin(cx)
				}
				return locales.OfflineLoadError(cx, st.Err)
			}, Style: theme.TypeCaption, StyleFunc: func() core.Style { return core.Style{Color: th.Muted()} }}}}
	}}
	list := core.Each(a.offlineShown, func(t openlist.OfflineTask) string {
		if t.Transfer {
			return "t" + t.ID
		}
		return "d" + t.ID
	}, func(cx *core.Scope, task func() openlist.OfflineTask, _ func() int) core.Node {
		return a.offlineCard(cx, task)
	})
	return core.Show{When: func() bool { st := a.offline.Get(); return st.Admin || st.Err != "" || len(st.Tasks) > 0 }, Then: func(cx *core.Scope) core.Node {
		return core.View{Style: core.Style{Gap: 10}, Children: []core.Node{
			row(8,
				core.View{Style: fillStyle, Children: []core.Node{txt(cx, locales.OfflineTasksTitle(cx), theme.TypeSmall.Merge(core.Style{FontWeight: ui.Semibold}), cSecond)}},
				core.Show{When: a.offlineHasDone, Then: func(cx *core.Scope) core.Node {
					return textButtonID(cx, "offline-clear-done", func() string { return locales.OfflineClearDone(cx) }, a.clearOfflineDone)
				}},
				iconButton(lucide.RefreshCw, locales.OfflineRefresh(cx), a.recheckOffline)),
			notice, list}}
	}}
}

// offlineStatus is the words for the state of a task.
func offlineStatus(cx *core.Scope, t openlist.OfflineTask) string {
	var s string
	switch t.State {
	case openlist.TaskPending:
		s = locales.OfflineStateWaiting(cx)
	case openlist.TaskRunning:
		s = locales.OfflineStateRunning(cx)
		if t.Transfer {
			s = locales.OfflineTransferTag(cx)
		}
	case openlist.TaskSucceeded:
		s = locales.OfflineStateDone(cx)
	case openlist.TaskCanceling, openlist.TaskFailing:
		s = locales.OfflineStateCanceling(cx)
	case openlist.TaskCanceled:
		s = locales.OfflineStateCanceled(cx)
	case openlist.TaskWaitingRetry, openlist.TaskBeforeRetry:
		s = locales.OfflineStateRetry(cx)
	default:
		s = locales.OfflineStateFailed(cx)
	}
	if t.State == openlist.TaskRunning || t.State == openlist.TaskPending {
		if t.Progress > 0 {
			s += " · " + itoa(int(t.Progress)) + "%"
		}
	}
	if t.Failed() && t.Error != "" {
		s += ": " + t.Error
	} else if t.Status != "" && !t.Finished() {
		s += " · " + t.Status
	}
	return s
}

// offlineTaskName turns OpenList's server-formatted Markdown links such as
// "transfer [](/downloads/.../settings) to [/local](/)" into plain readable
// text ("transfer settings to /local").
func offlineTaskName(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); {
		if name[i] != '[' {
			b.WriteByte(name[i])
			i++
			continue
		}
		closeBracket := strings.IndexByte(name[i+1:], ']')
		if closeBracket < 0 {
			b.WriteString(name[i:])
			break
		}
		closeBracket += i + 1
		if closeBracket+1 >= len(name) || name[closeBracket+1] != '(' {
			b.WriteString(name[i : closeBracket+1])
			i = closeBracket + 1
			continue
		}
		closeParen := strings.IndexByte(name[closeBracket+2:], ')')
		if closeParen < 0 {
			b.WriteString(name[i:])
			break
		}
		closeParen += closeBracket + 2
		label := strings.TrimSpace(name[i+1 : closeBracket])
		target := strings.TrimSpace(name[closeBracket+2 : closeParen])
		if label != "" {
			b.WriteString(label)
		} else if target != "" {
			cleaned := strings.TrimRight(strings.SplitN(target, "?", 2)[0], "/")
			if base := path.Base(cleaned); base != "" && base != "." && base != "/" {
				b.WriteString(base)
			} else {
				b.WriteString(target)
			}
		}
		i = closeParen + 1
	}
	return b.String()
}

// offlineCard is one offline task.
func (a *App) offlineCard(cx *core.Scope, task func() openlist.OfflineTask) core.Node {
	th := theme.Of(cx)
	t0 := task()
	title := offlineTaskName(t0.Name)
	glyph := lucide.CloudDownload
	if t0.Transfer {
		glyph = lucide.HardDriveUpload
	}
	statusColor := func(c theme.Colors) core.Color {
		t := task()
		switch {
		case t.Failed():
			return c.Danger()
		case t.State == openlist.TaskSucceeded:
			return c.Up()
		}
		return c.Muted()
	}
	bar := core.Show{When: func() bool { return !task().Finished() }, Then: func(cx *core.Scope) core.Node {
		return ui.Progress{Value: func() float32 { return float32(task().Progress) }, Label: title}
	}}
	act := func(svg func() *core.SVG, label, action string) core.Node {
		return ui.IconButton{Icon: svg, Label: label, OnPress: func() { a.offlineAction(task(), action) }, Size: 36, IconSize: 18}
	}
	actions := core.View{Style: core.Style{Direction: core.Row, Gap: 2, FlexShrink: core.NoShrink}, Children: []core.Node{
		core.Show{When: func() bool { return task().Failed() }, Then: func(cx *core.Scope) core.Node {
			return act(lucide.RotateCcw, locales.Retry(cx), "retry")
		}},
		core.Show{When: func() bool { return !task().Finished() },
			Then: func(cx *core.Scope) core.Node { return act(lucide.X, locales.CancelTask(cx), "cancel") },
			Else: func(cx *core.Scope) core.Node { return act(lucide.Trash, locales.RemoveRecord(cx), "delete") }},
	}}
	return core.View{Role: core.RoleGroup, Label: title, TestID: "offline-task",
		Style:     core.Style{Gap: 8, Padding: core.All(12), BorderWidth: 1, CornerRadius: theme.RadiusMD, BorderCurve: core.BorderCurveContinuous},
		StyleFunc: cardStyle(cx, theme.RadiusMD),
		Children: []core.Node{
			row(12,
				tile(cx, glyph, "", 36, 10),
				core.View{Style: fillStyle.Merge(core.Style{Gap: 2}), Children: []core.Node{
					core.Text{ContentFunc: func() string { return offlineTaskName(task().Name) }, MaxLines: 2, EllipsizeMode: core.EllipsizeTail, Style: theme.TypeBody,
						StyleFunc: func() core.Style { return core.Style{Color: th.Text()} }},
					core.Text{ContentFunc: func() string { return offlineStatus(cx, task()) }, MaxLines: 3, EllipsizeMode: core.EllipsizeTail, Style: theme.TypeCaption,
						StyleFunc: func() core.Style { return core.Style{Color: statusColor(th)} }},
				}},
				actions),
			bar,
		}}
}
