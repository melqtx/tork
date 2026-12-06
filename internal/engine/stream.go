package engine

import (
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/types"
)

// Torrent returns the live anacrolix torrent handle for h if present.
func (e *Engine) Torrent(h metainfo.Hash) (*torrent.Torrent, bool) {
	e.mu.RLock()
	it, ok := e.items[h]
	e.mu.RUnlock()
	if !ok || it == nil || it.t == nil {
		return nil, false
	}
	return it.t, true
}

// PrioritizeForPlayback applies a fast-start piece strategy for streaming a
// video file while downloading:
//   - First ~8 MiB (min 2 pieces) at PiecePriorityNow for instant first frame.
//   - Last ~2 MiB (min 2 pieces) at PiecePriorityNow so MP4 moov atoms and MKV
//     Cues/index metadata arrive immediately without stalling playback start.
//   - Next ~16 MiB after the head at PiecePriorityReadahead.
//   - Remaining pieces of the file at PiecePriorityNormal so playback pieces
//     always outrank background pieces.
//
// When streamOnly is true, unrelated files (excluding optional subFileIdx) are
// set to PiecePriorityNone so all swarm bandwidth focuses on the video.
func PrioritizeForPlayback(t *torrent.Torrent, videoIdx, subFileIdx int, streamOnly bool) {
	if t == nil || t.Info() == nil {
		return
	}
	files := t.Files()
	if videoIdx < 0 || videoIdx >= len(files) {
		return
	}
	if streamOnly {
		for i, f := range files {
			if i == videoIdx {
				continue
			}
			if i == subFileIdx {
				f.SetPriority(types.PiecePriorityHigh)
				continue
			}
			f.SetPriority(types.PiecePriorityNone)
		}
	} else if subFileIdx >= 0 && subFileIdx < len(files) {
		files[subFileIdx].SetPriority(types.PiecePriorityHigh)
	}

	vf := files[videoIdx]
	begin := vf.BeginPieceIndex()
	end := vf.EndPieceIndex()
	if end <= begin {
		return
	}
	pieceLen := t.Info().PieceLength
	if pieceLen <= 0 {
		pieceLen = 1 << 20
	}

	// Base priority for the full video file.
	vf.SetPriority(types.PiecePriorityNormal)

	headPieces := max(2, int((8<<20)/pieceLen))
	readaheadPieces := max(4, int((16<<20)/pieceLen))
	tailPieces := max(2, int((2<<20)/pieceLen))

	headEnd := min(end, begin+headPieces)
	readaheadEnd := min(end, headEnd+readaheadPieces)
	tailStart := max(begin, end-tailPieces)

	for i := begin; i < headEnd; i++ {
		t.Piece(i).SetPriority(types.PiecePriorityNow)
	}
	for i := headEnd; i < readaheadEnd; i++ {
		t.Piece(i).SetPriority(types.PiecePriorityReadahead)
	}
	for i := tailStart; i < end; i++ {
		t.Piece(i).SetPriority(types.PiecePriorityNow)
	}
}

// NonVideoExcluded returns the indices of all files in t except videoIdx and
// optional subFileIdx (pass -1 if none), so stream-only downloads never waste
// bandwidth on unrelated files.
func NonVideoExcluded(t *torrent.Torrent, videoIdx, subFileIdx int) []int {
	if t == nil || t.Info() == nil {
		return nil
	}
	files := t.Files()
	out := make([]int, 0, len(files))
	for i := range files {
		if i == videoIdx || i == subFileIdx {
			continue
		}
		out = append(out, i)
	}
	return out
}
