package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestStateIndexHandlesStructLiteralsAndMutations(t *testing.T) {
	s := &State{Entries: []Entry{
		{Magnet: "m1", Name: "one"},
		{Magnet: "m2", Name: "two"},
		{Magnet: "m3", Name: "three"},
	}}
	if e := s.Find("m2"); e == nil || e.Name != "two" {
		t.Fatalf("Find on struct literal = %+v", e)
	}
	// Mutating Entries directly (append / replace) must stay consistent.
	s.Entries = append(s.Entries, Entry{Magnet: "m4", Name: "four"})
	if e := s.Find("m4"); e == nil || e.Name != "four" {
		t.Fatalf("Find after direct append = %+v", e)
	}
	s.Entries[1].Magnet = "m2-renamed"
	if e := s.Find("m2"); e != nil {
		t.Fatalf("Find returned stale entry after in-place magnet change: %+v", e)
	}
	if e := s.Find("m2-renamed"); e == nil || e.Name != "two" {
		t.Fatalf("Find missed renamed magnet: %+v", e)
	}
	// Remove preserves order of remaining entries and updates indices.
	s.Remove("m2-renamed")
	if len(s.Entries) != 3 || s.Entries[0].Magnet != "m1" || s.Entries[1].Magnet != "m3" || s.Entries[2].Magnet != "m4" {
		t.Fatalf("Remove altered order: %+v", s.Entries)
	}
	s.Upsert(Entry{Magnet: "m4", Name: "four-updated"})
	if e := s.Find("m4"); e == nil || e.Name != "four-updated" {
		t.Fatalf("Upsert after Remove failed: %+v", e)
	}
	if s.Find("missing") != nil {
		t.Fatal("Find returned non-nil for missing magnet")
	}
}

func TestStateProgressSavesSkipRedundantBackupWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := &State{Entries: []Entry{{Magnet: "m1", Name: "iso", Length: 1000}}}
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	// First metadata change updates primary; .lastgood already matches previous.
	s.Entries[0].Name = "iso-v2"
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	// Progress update triggers backup of iso-v2 (metadata changed since v1).
	s.Entries[0].BytesCompleted = 100
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	backupInfo1, err := os.Stat(path + ".lastgood")
	if err != nil {
		t.Fatal(err)
	}
	// Subsequent rapid progress-only saves must NOT rewrite .lastgood.
	for i := int64(200); i <= 500; i += 100 {
		s.Entries[0].BytesCompleted = i
		if err := s.Save(path); err != nil {
			t.Fatal(err)
		}
	}
	backupInfo2, err := os.Stat(path + ".lastgood")
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(backupInfo1, backupInfo2) {
		t.Fatal("rapid progress-only saves unnecessarily rewrote .lastgood")
	}
	// Identical save is a complete no-op (primary file inode untouched).
	primaryInfo1, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	primaryInfo2, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(primaryInfo1, primaryInfo2) {
		t.Fatal("identical Save unnecessarily rewrote primary state file")
	}
}

func TestStateCloneDeepCopiesMutableFields(t *testing.T) {
	now := time.Now().UTC()
	wantTime := now
	orig := &State{
		Preferences: json.RawMessage(`{"sort":"seeders"}`),
		Entries: []Entry{{
			Magnet:      "m1",
			Name:        "payload",
			PendingMove: &MoveTarget{DownloadDir: "/a", DataPath: "/a/payload", Category: "movies"},
			Seed:        Bool(true),
			CompletedAt: &now,
			Excluded:    []int{1, 2},
		}},
	}
	cp := orig.Clone()
	// Mutate every mutable field in orig.
	orig.Preferences[0] = 'X'
	orig.Entries[0].PendingMove.Category = "books"
	*orig.Entries[0].Seed = false
	*orig.Entries[0].CompletedAt = wantTime.Add(time.Hour)
	orig.Entries[0].Excluded[0] = 99

	if string(cp.Preferences) != `{"sort":"seeders"}` {
		t.Fatalf("Preferences aliased: %s", cp.Preferences)
	}
	if cp.Entries[0].PendingMove.Category != "movies" {
		t.Fatalf("PendingMove aliased: %+v", cp.Entries[0].PendingMove)
	}
	if !*cp.Entries[0].Seed {
		t.Fatal("Seed pointer aliased")
	}
	if !cp.Entries[0].CompletedAt.Equal(wantTime) {
		t.Fatal("CompletedAt pointer aliased")
	}
	if cp.Entries[0].Excluded[0] != 1 {
		t.Fatalf("Excluded slice aliased: %v", cp.Entries[0].Excluded)
	}
}

func TestAsyncSaverCoalescesAndFlushes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	saver := NewAsyncSaver(path, 5*time.Second)

	s := &State{Entries: []Entry{{Magnet: "m1", Name: "item"}}}
	// Schedule a rapid burst of 200 progress updates; caller keeps mutating s.
	for i := int64(1); i <= 200; i++ {
		s.Entries[0].BytesCompleted = i
		saver.Schedule(s)
	}
	// Flush cuts short the 5s debounce immediately and writes the latest snapshot.
	start := time.Now()
	if err := saver.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("Flush waited for debounce: %v", time.Since(start))
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Entries) != 1 || loaded.Entries[0].BytesCompleted != 200 {
		t.Fatalf("loaded state = %+v, want BytesCompleted=200", loaded.Entries)
	}

	// Schedule one more update and verify Close() flushes it cleanly.
	s.Entries[0].BytesCompleted = 999
	s.Entries[0].Done = true
	saver.Schedule(s)
	if err := saver.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close is idempotent.
	if err := saver.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	loaded, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Entries[0].Done || loaded.Entries[0].BytesCompleted != 999 {
		t.Fatalf("Close did not flush pending snapshot: %+v", loaded.Entries[0])
	}
}

func TestAsyncSaverConcurrentScheduleAndFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	saver := NewAsyncSaver(path, 5*time.Millisecond)
	defer saver.Close()

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			local := &State{Entries: []Entry{{Magnet: fmt.Sprintf("m-%d", id), Name: "concurrent"}}}
			for i := 0; i < 25; i++ {
				local.Entries[0].BytesCompleted = int64(i)
				saver.Schedule(local)
				if i%10 == 0 {
					if err := saver.Flush(); err != nil {
						t.Errorf("Flush: %v", err)
					}
				}
			}
		}(g)
	}
	wg.Wait()
	if err := saver.Flush(); err != nil {
		t.Fatalf("final Flush: %v", err)
	}
}

func BenchmarkFind1000(b *testing.B) {
	s := &State{}
	for i := 0; i < 1000; i++ {
		s.Upsert(Entry{Magnet: fmt.Sprintf("magnet:?xt=urn:btih:%040d", i), Name: fmt.Sprintf("item-%d", i)})
	}
	target := fmt.Sprintf("magnet:?xt=urn:btih:%040d", 999)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if s.Find(target) == nil {
			b.Fatal("not found")
		}
	}
}

func BenchmarkStateSaveProgress(b *testing.B) {
	path := filepath.Join(b.TempDir(), "state.json")
	s := &State{}
	for i := 0; i < 50; i++ {
		s.Upsert(Entry{Magnet: fmt.Sprintf("magnet:?xt=urn:btih:%040d", i), Name: fmt.Sprintf("item-%d", i), Length: 1 << 30})
	}
	if err := s.Save(path); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Entries[0].BytesCompleted = int64(i + 1)
		if err := s.Save(path); err != nil {
			b.Fatal(err)
		}
	}
}
