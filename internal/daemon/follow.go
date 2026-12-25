package daemon

import (
	"context"
	"time"

	"github.com/JiehoonKwak/rex-micro/internal/agents"
	"github.com/JiehoonKwak/rex-micro/internal/config"
	"github.com/JiehoonKwak/rex-micro/internal/rex"
)

// watchRex keeps one Rex watcher running and hands its snapshots to the loop
// until ctx ends. A lost connection (Rex quit or restarted) is retried every
// poll interval; restartRex restarts it at once, also during that wait.
func (d *daemon) watchRex(ctx context.Context) {
	defer close(d.watchDone)
	send := func(s snapshot) bool {
		select {
		case d.snapshots <- s:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for ctx.Err() == nil {
		select { // a restart asked for before this run began is this run
		case <-d.rewake:
		default:
		}
		run, cancel := context.WithCancel(ctx)
		d.rewatch.Store(&cancel)
		err := d.rex.Watch(run, time.Duration(d.poll.Load()), d.refresh, func(panes []rex.Pane) {
			send(snapshot{panes, nil})
		})
		restarted := run.Err() != nil
		cancel()
		if err == nil || restarted {
			continue
		}
		if !send(snapshot{nil, err}) {
			return
		}
		select {
		case <-time.After(time.Duration(d.poll.Load())):
		case <-d.refresh:
		case <-d.rewake:
		case <-ctx.Done():
		}
	}
}

// restartRex makes watchRex start over with the current [rex] settings.
func (d *daemon) restartRex() {
	if stop := d.rewatch.Load(); stop != nil {
		(*stop)()
	}
	select {
	case d.rewake <- struct{}{}:
	default:
	}
}

func (d *daemon) onSnapshot(s snapshot) {
	if s.err != nil {
		if d.status.RexErr != s.err.Error() {
			d.logger.Printf("rex: %v", s.err)
		}
		d.status.RexErr = s.err.Error()
		d.rex.ForgetApp()
		d.rex.Close()
		d.panes = nil // Rex quit or crashed: its panes are gone until it answers, as a host's are
	} else {
		d.status.RexErr = ""
		d.panes = s.panes
	}
	d.assign()
	d.eng.SetPanes(d.panes, d.slots)
	if s.err == nil {
		d.followContext()
	}
	d.render(false)
	if d.eng.KeysShown() {
		d.onKeys(true) // an Agent Key's agent or message may have changed
	}
}

// assign gives the Agent Keys their agents. While this Mac's Rex is not
// answering they have none, so they go dark and target nothing; the
// assigner is not asked then, so it keeps each agent's key for when Rex is
// back.
func (d *daemon) assign() {
	if d.status.RexErr == "" {
		d.slots = d.assigner.Assign(d.panes, d.cfg.Agents)
		return
	}
	for i := range d.slots {
		d.slots[i] = agents.Slot{State: "empty"}
	}
}

// pollFront watches which app is in front and hands each change to the loop.
func (d *daemon) pollFront(stop <-chan struct{}) {
	last := ""
	t := time.NewTicker(frontPoll)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		app := d.frontApp()
		if app == "" || app == last {
			continue
		}
		last = app
		select { // keep only the newest
		case <-d.fronts:
		default:
		}
		d.fronts <- app
	}
}

var frontPoll = 300 * time.Millisecond

// followContext gives the engine the app in front and, inside Rex, the
// program in the pane Rex shows, so layers with match rules take over.
func (d *daemon) followContext() {
	program := ""
	if config.AppName(d.front) == config.RexApp {
		if p := rex.Current(d.panes); p != nil {
			program = p.Program
		}
	}
	d.status.FrontApp, d.status.Program = d.front, program
	d.context.Store(&[2]string{d.front, program})
	d.eng.SetContext(d.front, program)
}
