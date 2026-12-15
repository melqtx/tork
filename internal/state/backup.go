package state

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"time"
)

const backupMinInterval = 30 * time.Second

// saveCache caches the last written primary state and .lastgood snapshot in
// memory so steady-state saves skip reading + JSON-unmarshaling the primary
// file on disk and avoid redundant second fsyncs on .lastgood.
type saveCache struct {
	path           string
	lastSaved      []byte
	lastSavedInfo  os.FileInfo
	lastSavedMeta  uint64
	lastBackup     []byte
	lastBackupMeta uint64
	lastBackupAt   time.Time
	hasBackup      bool
}

func (c *saveCache) seedFromLoad(path string, diskBytes []byte, info os.FileInfo, diskMeta uint64, restoredBackup []byte) {
	c.path = path
	if len(diskBytes) > 0 {
		c.lastSaved = append([]byte(nil), diskBytes...)
		c.lastSavedInfo = info
		c.lastSavedMeta = diskMeta
	}
	if len(restoredBackup) > 0 {
		c.lastBackup = append([]byte(nil), restoredBackup...)
		c.lastBackupMeta = diskMeta
		c.lastBackupAt = time.Now()
		c.hasBackup = true
	}
}

func (c *saveCache) save(path string, s *State) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	pending := false
	for i := range s.Entries {
		if s.Entries[i].PendingMove != nil {
			pending = true
			break
		}
	}
	meta := stateMetaFingerprint(s)

	if c.path != path {
		*c = saveCache{path: path}
	}

	info, statErr := os.Stat(path)
	if statErr != nil && !os.IsNotExist(statErr) {
		return fmt.Errorf("read previous state: %w", statErr)
	}
	if statErr == nil && info.IsDir() {
		return fmt.Errorf("read previous state: %s is a directory", path)
	}

	diskMatchedCache := statErr == nil &&
		c.lastSaved != nil &&
		c.lastSavedInfo != nil &&
		os.SameFile(c.lastSavedInfo, info) &&
		info.Size() == c.lastSavedInfo.Size() &&
		info.ModTime().Equal(c.lastSavedInfo.ModTime())

	// Fast no-op path: primary file on disk is untouched, content is byte-for-byte
	// identical, backup is already recorded, and no move intent needs flushing.
	if diskMatchedCache && !pending && c.hasBackup && bytes.Equal(data, c.lastSaved) {
		return nil
	}

	var previous []byte
	var previousMeta uint64
	var previousValid bool

	switch {
	case os.IsNotExist(statErr) || pending:
		previous = data
		previousMeta = meta
		previousValid = true
	case diskMatchedCache:
		previous = c.lastSaved
		previousMeta = c.lastSavedMeta
		previousValid = true
	default:
		// First save against a pre-existing file not loaded by Load(), or the
		// file on disk was modified/corrupted externally since our last write.
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read previous state: %w", err)
		}
		var valid *State
		if json.Unmarshal(raw, &valid) == nil && valid != nil {
			previous = raw
			previousMeta = stateMetaFingerprint(valid)
			previousValid = true
		}
	}

	if previousValid {
		needBackup := false
		switch {
		case !c.hasBackup:
			needBackup = true
		case bytes.Equal(c.lastBackup, previous):
			needBackup = false
		case pending:
			needBackup = true
		case previousMeta != c.lastBackupMeta:
			needBackup = true
		case time.Since(c.lastBackupAt) >= backupMinInterval:
			needBackup = true
		}
		if needBackup {
			if err := writeStateFile(path+".lastgood", previous); err != nil {
				return fmt.Errorf("back up state: %w", err)
			}
			c.lastBackup = append(c.lastBackup[:0], previous...)
			c.lastBackupMeta = previousMeta
			c.lastBackupAt = time.Now()
			c.hasBackup = true
		}
	}

	if err := writeStateFile(path, data); err != nil {
		return err
	}
	c.lastSaved = data
	c.lastSavedMeta = meta
	c.lastSavedInfo, _ = os.Stat(path)
	return nil
}

// stateMetaFingerprint hashes all structural/metadata fields of State except
// progress counters (BytesCompleted and Length), allowing progress-only saves
// to skip redundant .lastgood writes without missing metadata changes.
func stateMetaFingerprint(s *State) uint64 {
	h := fnv.New64a()
	var buf [8]byte
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:], v)
		_, _ = h.Write(buf[:])
	}
	writeStr := func(v string) {
		writeU64(uint64(len(v)))
		if len(v) > 0 {
			_, _ = h.Write([]byte(v))
		}
	}
	writeBool := func(v bool) {
		if v {
			buf[0] = 1
		} else {
			buf[0] = 0
		}
		_, _ = h.Write(buf[:1])
	}

	writeU64(uint64(len(s.Preferences)))
	if len(s.Preferences) > 0 {
		_, _ = h.Write(s.Preferences)
	}
	writeU64(uint64(len(s.Entries)))
	for i := range s.Entries {
		e := &s.Entries[i]
		writeStr(e.Magnet)
		writeStr(e.Name)
		writeStr(e.CategorySource)
		writeStr(e.Category)
		writeStr(e.SHA256)
		writeStr(e.ChecksumAlgorithm)
		writeStr(e.Checksum)
		writeU64(uint64(e.ExpectedSize))
		writeBool(e.LockToOrigin)
		writeU64(uint64(e.AddedAt.UnixNano()))
		writeBool(e.Paused)
		writeBool(e.Done)
		writeStr(e.DownloadDir)
		writeStr(e.DataPath)
		if e.PendingMove != nil {
			writeBool(true)
			writeStr(e.PendingMove.DownloadDir)
			writeStr(e.PendingMove.DataPath)
			writeStr(e.PendingMove.Category)
			writeStr(e.PendingMove.CategorySource)
		} else {
			writeBool(false)
		}
		writeBool(e.NeedsRelink)
		if e.Seed != nil {
			writeBool(true)
			writeBool(*e.Seed)
		} else {
			writeBool(false)
		}
		if e.CompletedAt != nil {
			writeBool(true)
			writeU64(uint64(e.CompletedAt.UnixNano()))
		} else {
			writeBool(false)
		}
		writeU64(uint64(len(e.Excluded)))
		for _, idx := range e.Excluded {
			writeU64(uint64(idx))
		}
	}
	return h.Sum64()
}

func writeStateFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Sync(); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
