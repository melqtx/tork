package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/anacrolix/torrent/metainfo"
)

// SetPreviewDownloadDir updates the destination folder for a previewing torrent
// without dropping active peers or interrupting metadata discovery. The actual
// storage binding is reconciled once when StartDownload begins.
func (e *Engine) SetPreviewDownloadDir(h metainfo.Hash, dir string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("choose a download folder")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("resolve preview folder: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("open preview folder: %w", err)
	}
	if !info.IsDir() {
		return errors.New("preview destination must be a folder")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	it, ok := e.items[h]
	if !ok || !it.preview || it.t == nil || e.closing {
		return errors.New("only a new preview can change its download folder")
	}
	if it.downloadDir == dir {
		return nil
	}
	it.downloadDir = dir
	it.dataPath = torrentDataPath(it)
	return nil
}
