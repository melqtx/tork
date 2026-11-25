// Package state persists the list of added torrents so they resume on restart.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

type Entry struct {
	// Magnet is the resume key: a magnet URI for torrents, or the https URL
	// for ISO-shelf images downloaded directly (distros without torrents).
	Magnet            string      `json:"magnet"`
	Name              string      `json:"name"`
	CategorySource    string      `json:"category_source,omitempty"`
	Category          string      `json:"category,omitempty"`
	SHA256            string      `json:"sha256,omitempty"` // expected digest for direct downloads
	ChecksumAlgorithm string      `json:"checksum_algorithm,omitempty"`
	Checksum          string      `json:"checksum,omitempty"`
	ExpectedSize      int64       `json:"expected_size,omitempty"`
	LockToOrigin      bool        `json:"lock_to_origin,omitempty"`
	AddedAt           time.Time   `json:"added_at"`
	Paused            bool        `json:"paused"`
	Done              bool        `json:"done"`
	DownloadDir       string      `json:"download_dir,omitempty"`
	DataPath          string      `json:"data_path,omitempty"`
	PendingMove       *MoveTarget `json:"pending_move,omitempty"`
	NeedsRelink       bool        `json:"needs_relink,omitempty"`
	Seed              *bool       `json:"seed,omitempty"`
	BytesCompleted    int64       `json:"bytes_completed,omitempty"`
	Length            int64       `json:"length,omitempty"`
	CompletedAt       *time.Time  `json:"completed_at,omitempty"`
	Excluded          []int       `json:"excluded,omitempty"`
}

type State struct {
	Entries     []Entry         `json:"entries"`
	Preferences json.RawMessage `json:"preferences,omitempty"`

	index      map[string]int
	indexedLen int
	cache      saveCache
}

// Load restores a last-good snapshot when the primary state is missing or damaged.
func Load(path string) (*State, error) {
	data, err := os.ReadFile(path)
	missing := os.IsNotExist(err)
	if err != nil && !missing {
		return nil, fmt.Errorf("read state: %w", err)
	}
	var s *State
	var diskBytes []byte
	var restoredBackup []byte
	if !missing {
		s, err = decodeState(data)
		if err == nil {
			diskBytes = data
		}
	}
	if missing || err != nil {
		backup, backupErr := os.ReadFile(path + ".lastgood")
		if missing && os.IsNotExist(backupErr) {
			return &State{}, nil
		}
		if !missing {
			if preserveErr := writeStateFile(path+".bak", data); preserveErr != nil {
				return nil, fmt.Errorf("preserve damaged state: %w", preserveErr)
			}
		}
		if backupErr != nil {
			return nil, fmt.Errorf("recover state from %s.lastgood: %w", path, errors.Join(err, backupErr))
		}
		s, err = decodeState(backup)
		if err != nil {
			return nil, fmt.Errorf("invalid last-good state: %w", err)
		}
		if err := writeStateFile(path, backup); err != nil {
			return nil, fmt.Errorf("restore state: %w", err)
		}
		diskBytes = backup
		restoredBackup = backup
		fmt.Fprintf(os.Stderr, "tork: restored download state from %s.lastgood\n", path)
	}
	// Seed the save cache using the on-disk snapshot before recoverMove mutates
	// entries in memory, so Save() knows the exact bytes currently on disk.
	diskMeta := stateMetaFingerprint(s)
	info, _ := os.Stat(path)
	s.cache.seedFromLoad(path, diskBytes, info, diskMeta, restoredBackup)
	for i := range s.Entries {
		recoverMove(&s.Entries[i])
	}
	s.rebuildIndex()
	return s, nil
}

func decodeState(data []byte) (*State, error) {
	var s *State
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, errors.New("state must be a JSON object")
	}
	return s, nil
}

// Save writes atomically via temp file + rename.
func (s *State) Save(path string) error {
	return s.cache.save(path, s)
}

func (s *State) rebuildIndex() {
	if s.index == nil {
		s.index = make(map[string]int, len(s.Entries))
	} else {
		clear(s.index)
	}
	for i := range s.Entries {
		if _, exists := s.index[s.Entries[i].Magnet]; !exists {
			s.index[s.Entries[i].Magnet] = i
		}
	}
	s.indexedLen = len(s.Entries)
}

func (s *State) ensureIndex() {
	if s.index == nil || s.indexedLen != len(s.Entries) {
		s.rebuildIndex()
	}
}

func (s *State) lookupIndex(magnet string) (int, bool) {
	s.ensureIndex()
	if idx, ok := s.index[magnet]; ok {
		if idx >= 0 && idx < len(s.Entries) && s.Entries[idx].Magnet == magnet {
			return idx, true
		}
		// Direct mutation of s.Entries[idx].Magnet invalidated the index.
		s.rebuildIndex()
		idx, ok = s.index[magnet]
		return idx, ok
	}
	return -1, false
}

// Upsert adds the entry or replaces an existing one with the same magnet.
func (s *State) Upsert(e Entry) {
	if idx, ok := s.lookupIndex(e.Magnet); ok {
		s.Entries[idx] = e
		return
	}
	s.index[e.Magnet] = len(s.Entries)
	s.Entries = append(s.Entries, e)
	s.indexedLen = len(s.Entries)
}

func (s *State) Remove(magnet string) {
	idx, ok := s.lookupIndex(magnet)
	if !ok {
		return
	}
	// If the index had one entry per slice element (normal invariant), remove
	// in-place while preserving order and updating shifted indices.
	if len(s.index) == len(s.Entries) {
		copy(s.Entries[idx:], s.Entries[idx+1:])
		s.Entries[len(s.Entries)-1] = Entry{}
		s.Entries = s.Entries[:len(s.Entries)-1]
		delete(s.index, magnet)
		for j := idx; j < len(s.Entries); j++ {
			s.index[s.Entries[j].Magnet] = j
		}
		s.indexedLen = len(s.Entries)
		return
	}
	// Fallback when direct struct literals introduced duplicate magnets.
	dst := s.Entries[:0]
	for _, e := range s.Entries {
		if e.Magnet != magnet {
			dst = append(dst, e)
		}
	}
	clear(s.Entries[len(dst):])
	s.Entries = dst
	s.rebuildIndex()
}

func (s *State) Find(magnet string) *Entry {
	if idx, ok := s.lookupIndex(magnet); ok {
		return &s.Entries[idx]
	}
	return nil
}

// FindCopy returns a value copy of the entry for magnet.
func (s *State) FindCopy(magnet string) (Entry, bool) {
	if idx, ok := s.lookupIndex(magnet); ok {
		e := s.Entries[idx]
		if len(e.Excluded) > 0 {
			e.Excluded = append([]int(nil), e.Excluded...)
		}
		return e, true
	}
	return Entry{}, false
}

// Clone returns a deep copy of the state safe for concurrent background saving.
func (s *State) Clone() *State {
	if s == nil {
		return nil
	}
	cp := &State{}
	if len(s.Preferences) > 0 {
		cp.Preferences = append(json.RawMessage(nil), s.Preferences...)
	}
	if len(s.Entries) > 0 {
		cp.Entries = make([]Entry, len(s.Entries))
		for i, e := range s.Entries {
			if e.PendingMove != nil {
				mv := *e.PendingMove
				e.PendingMove = &mv
			}
			if e.Seed != nil {
				v := *e.Seed
				e.Seed = &v
			}
			if e.CompletedAt != nil {
				t := *e.CompletedAt
				e.CompletedAt = &t
			}
			if len(e.Excluded) > 0 {
				e.Excluded = append([]int(nil), e.Excluded...)
			}
			cp.Entries[i] = e
		}
	}
	return cp
}

func Bool(v bool) *bool { return &v }

func (e Entry) SeedEnabled(defaultSeed bool) bool {
	if e.Seed == nil {
		return defaultSeed
	}
	return *e.Seed
}
