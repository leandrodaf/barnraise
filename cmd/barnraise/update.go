package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/leandrodaf/barnraise/internal/domain"
)

// Single version across the cluster: every machine publishes its own binary
// in its object store; a machine that finds a newer version on a peer with
// the same platform fetches it (by hash), verifies it, swaps its executable
// and restarts — only when no agent session is running, so no step breaks.

func platform() string { return runtime.GOOS + "/" + runtime.GOARCH }

// publishBinary stores this binary in the object store and returns its hash.
func (d *daemon) publishBinary(ctx context.Context) string {
	exe, err := executable()
	if err != nil || d.blobs == nil {
		return ""
	}
	f, err := os.Open(exe)
	if err != nil {
		return ""
	}
	defer f.Close()
	h, err := d.blobs.Put(ctx, f)
	if err != nil {
		d.log.Warn("publish binary", "err", err)
		return ""
	}
	return h
}

// watchVersions updates this machine when a peer runs a newer version.
func (d *daemon) watchVersions(ctx context.Context, self string) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	var draining time.Time // when new sessions stopped starting for an update
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if os.Getenv("BARNRAISE_NO_SELF_UPDATE") != "" {
			continue
		}
		// A newer binary installed over this one (make build && install):
		// the daemon restarts on it once nothing is in flight, instead of a
		// restart by hand stopping the checks and sessions running.
		if v := installedNewer(); v != "" {
			// This daemon read the version of the new binary and will
			// restart on it: it is not a change made behind Barnraise.
			d.svc.AcceptInstalledBinary()
			if n := d.svc.WorkInFlight(); n > 0 {
				if draining.IsZero() {
					draining = time.Now()
					d.svc.Runtime().SetDraining(true)
					d.log.Info("a newer binary is installed; waiting for the work in flight", "version", v, "in_flight", n)
				}
				if d.keepWaiting(draining, localDrainLimit) {
					continue
				}
			}
			d.log.Info("a newer binary is installed; restarting on it", "version", v, "current", version)
			// The sessions still running after the wait stop here, each saving
			// its step, as the update from a peer does: exec'd over them, they
			// ran on unseen, two agents in one worktree, until the next daemon
			// ended them with their work unsaved (one-more-bastion I-172).
			d.svc.Runtime().StopAll()
			exe, _ := executable()
			d.stopNATS()
			d.closeTailnet()
			_ = d.store.Close()
			_ = os.Remove(d.pidFile)
			if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
				d.log.Warn("restart on the installed binary", "err", err)
			}
			return
		}
		if d.blobs == nil {
			continue
		}
		var target *domain.Machine
		for _, name := range d.svc.Projects() {
			p, err := d.svc.Project(name)
			if err != nil {
				continue
			}
			for _, m := range p.Snapshot().Machines {
				if m.Name == d.df.Machine || m.Binary == "" || m.Binary == self || m.Platform != platform() || m.Left {
					continue
				}
				if b := (domain.Build{Version: m.Version, Time: m.BuildTime}); b.Newer(selfBuild()) && (target == nil || b.Newer(domain.Build{Version: target.Version, Time: target.BuildTime})) {
					mm := *m
					target = &mm
				}
			}
		}
		if target == nil {
			if !draining.IsZero() { // the newer machine left: work goes on here
				d.svc.Runtime().SetDraining(false)
				d.svc.Runtime().SetHoldChecks(false)
				draining = time.Time{}
			}
			continue
		}
		// The running sessions and checks end first: no new one starts
		// meanwhile, and after drainLimit they are stopped (their steps start
		// again later).
		if n := d.svc.WorkInFlight(); n > 0 {
			if draining.IsZero() {
				draining = time.Now()
				d.svc.Runtime().SetDraining(true)
				d.log.Info("a newer version runs on the cluster; waiting for the running sessions", "from", target.Name, "version", target.Version, "sessions", n)
			}
			if d.keepWaiting(draining, drainLimit) {
				continue
			}
		}
		if err := d.selfUpdate(ctx, target); err != nil {
			d.svc.Runtime().SetDraining(false)
			d.svc.Runtime().SetHoldChecks(false)
			draining = time.Time{}
			d.log.Warn("self-update", "from", target.Name, "version", target.Version, "err", err)
			d.svc.NoteUpdateFailed(ctx, target.Name, target.Version, err)
			continue
		}
		return
	}
}

// keepWaiting says whether an update that began waiting at since still
// waits for the work in flight. Past sessionLimit only the checks running
// keep it waiting, up to checkDrainLimit: new checks still wait, but the
// sessions start again, as a stopped session sets back only its step. A
// device check on main ran for hours and held every agent of the machine
// that long, an item sent back to rework left with no implementer for two
// hours (nobira I-106).
func (d *daemon) keepWaiting(since time.Time, sessionLimit time.Duration) bool {
	rt := d.svc.Runtime()
	if time.Since(since) < sessionLimit {
		return true
	}
	if d.svc.ChecksInFlight() > 0 && time.Since(since) < checkDrainLimit {
		if rt.Draining() {
			rt.SetHoldChecks(true)
			rt.SetDraining(false)
		}
		return true
	}
	return false
}

// drainLimit is how long an update waits for the running sessions to end.
const drainLimit = 30 * time.Minute

// checkDrainLimit is how long an update waits for a check already running:
// no new one starts meanwhile, and stopping one halfway loses the whole run
// (nobira's device check, an hour and a half, was cut and asked again at each
// update).
const checkDrainLimit = 3 * time.Hour

// localDrainLimit is how long a binary installed here waits for the work in
// flight: no new work starts meanwhile, which costs more than the few
// steps a restart sets back.
const localDrainLimit = 10 * time.Minute

func (d *daemon) selfUpdate(ctx context.Context, m *domain.Machine) error {
	d.log.Info("a newer version runs on the cluster; updating", "from", m.Name, "version", m.Version, "current", version)
	rc, err := d.blobs.Get(ctx, m.Binary)
	if err != nil {
		return fmt.Errorf("fetch binary %s: %w", m.Binary, err)
	}
	defer rc.Close()
	exe, err := executable()
	if err != nil {
		return err
	}
	tmp := exe + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), rc); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != m.Binary {
		os.Remove(tmp)
		return fmt.Errorf("binary hash mismatch: got %s, want %s", got, m.Binary)
	}
	// Stop first, then swap: while the sessions drain the runtime must not
	// see a binary on disk that is not the one it runs (its trust check
	// took that for a tampered hook and gave every item away).
	d.log.Info("new binary ready; stopping to restart", "version", m.Version)
	d.svc.Runtime().StopAll()
	if err := os.Rename(tmp, exe); err != nil {
		os.Remove(tmp)
		d.log.Warn("the new binary could not replace the old one; restarting on the old one", "err", err)
	} else {
		d.log.Info("binary replaced; restarting", "version", m.Version)
	}
	d.stopNATS()
	d.closeTailnet()
	_ = d.store.Close()
	_ = os.Remove(d.pidFile)
	return syscall.Exec(exe, os.Args, os.Environ())
}

// installedNewer is the version of the binary now at this process's path
// when it is newer than the one running, "" otherwise.
var (
	exeSeen  time.Time // the binary's modification time last read
	exeNewer string    // what it said then
)

func installedNewer() string {
	exe, err := executable()
	if err != nil {
		return ""
	}
	st, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	if st.ModTime().Equal(exeSeen) {
		return exeNewer // unchanged since last read
	}
	v, ok := readNewer(exe)
	if !ok {
		// Read while install was still writing it: try again next time
		// rather than remember a failure.
		return ""
	}
	exeSeen, exeNewer = st.ModTime(), v
	return exeNewer
}

func readNewer(exe string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, "version").Output()
	if err != nil {
		return "", false
	}
	v := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	if v == "" {
		return "", false
	}
	if v != version && (domain.Build{Version: v}).Newer(domain.Build{Version: version}) {
		return v, true
	}
	return "", true
}

// executable is the path of this program. An install that replaces the
// file (mv, install(1), a package manager) unlinks the running one, and
// Linux then names it "<path> (deleted)": the path to stat, read and exec
// for the new binary is the one without that mark, or the daemon never
// sees the newer version and keeps refusing sessions over the changed file.
func executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return installedPath(exe), nil
}

// installedPath is where the file of exe is installed, without the mark
// Linux adds to the path of an unlinked running program.
func installedPath(exe string) string {
	return strings.TrimSuffix(exe, " (deleted)")
}
