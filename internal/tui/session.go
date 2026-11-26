package tui

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/melqtx/tork/internal/engine"
	"github.com/melqtx/tork/internal/intake"
)

// AttachSession restores the terminal, retaining the model's search, selection,
// and file choices. An explicit CLI target still uses the normal preview flow.
func (a *App) AttachSession(target *intake.Target) (tea.Cmd, error) {
	a.background = true
	a.detached = false
	a.refreshDownloadItems()
	if target != nil {
		if a.navigationLocked() {
			return nil, fmt.Errorf("finish or cancel the open dialog before opening another torrent")
		}
		if err := a.OpenTarget(*target); err != nil {
			return nil, err
		}
		cmd := a.startup
		a.startup = nil
		return cmd, nil
	}
	if a.screen == screenSearch && !a.search.menuFocused {
		return a.search.input.Focus(), nil
	}
	if a.screen == screenSources {
		a.invalidateSourceCache()
		return a.checkEnabledSources(false), nil
	}
	return nil, nil
}

func (a *App) DetachSession() tea.Cmd {
	a.detached = true
	a.search.input.Blur()
	// A pending clipboard lookup belongs to the terminal that requested it.
	// Approved downloads may continue, but a late copy must not reach a new UI.
	if a.results.resolving && a.results.resolveYank {
		a.cancelResolve()
	}
	return nil
}

// CheckpointSession runs on the owning event loop, including when there is no
// terminal attached. Metadata-only previews are never inserted into the resume
// list: only downloads the user already approved are persisted.
func (a *App) CheckpointSession() error {
	if a.downloads.moving || a.downloads.bulk != nil {
		return fmt.Errorf("a transfer action is running; retry tork stop in a moment")
	}
	if a.pendingAdds > 0 {
		return fmt.Errorf("a download is still being queued; retry tork stop in a moment")
	}
	a.downloads.snaps = a.eng.Snapshots()
	for _, snap := range a.downloads.snaps {
		if e := a.st.Find(snap.Magnet); e != nil {
			applySnapshotToEntry(e, snap)
			if snap.State == engine.StateDone || snap.State == engine.StateSeeding {
				e.Done = true
				if e.CompletedAt == nil {
					now := time.Now().UTC()
					e.CompletedAt = &now
				}
			}
		}
	}
	if a.saver != nil {
		return a.saver.SaveNow(a.st)
	}
	return a.st.Save(a.cfg.StatePath())
}

func (a *App) SessionStatus() string {
	if a.eng == nil {
		return "0 active · 0 seeding"
	}
	active, seeding := a.eng.Counts()
	return fmt.Sprintf("%d active · %d seeding", active, seeding)
}
