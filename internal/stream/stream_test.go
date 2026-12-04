package stream

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

func TestIsVideoPath(t *testing.T) {
	for _, p := range []string{"Movie.2024.1080p.mkv", "clip.MP4", "show/s01e01.webm", "film.m4v"} {
		if !IsVideoPath(p) {
			t.Errorf("IsVideoPath(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"readme.txt", "movie.mp4.exe", "subs.srt", "poster.jpg"} {
		if IsVideoPath(p) {
			t.Errorf("IsVideoPath(%q) = true, want false", p)
		}
	}
}

func TestBuildPlayerCommand(t *testing.T) {
	cmd := BuildPlayerCommand(PlayerSpec{Name: "mpv", Bin: "/usr/bin/mpv"}, "http://127.0.0.1:9999/s/tok/film.mkv", "Big Buck Bunny", "http://127.0.0.1:9999/sub/tok/film.srt")
	joined := strings.Join(cmd.Args, " ")
	if !strings.Contains(joined, "--force-media-title=Big Buck Bunny") || !strings.Contains(joined, "--sub-file=http://127.0.0.1:9999/sub/tok/film.srt") {
		t.Fatalf("unexpected mpv args: %v", cmd.Args)
	}

	iina := BuildPlayerCommand(PlayerSpec{Name: "iina", Bin: "/Applications/IINA.app/Contents/MacOS/iina-cli"}, "http://127.0.0.1:9999/s/tok/film.mkv", "Test", "")
	if len(iina.Args) < 3 || iina.Args[1] != "--no-stdin" {
		t.Fatalf("unexpected iina args: %v", iina.Args)
	}
}

func TestStreamServerServesRangeAndSubtitle(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "BigBuck")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	videoData := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
	sampleData := []byte("tiny sample clip")
	subData := []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n")

	if err := os.WriteFile(filepath.Join(root, "BigBuck.1080p.mkv"), videoData, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "BigBuck.sample.mkv"), sampleData, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "BigBuck.1080p.en.srt"), subData, 0o644); err != nil {
		t.Fatal(err)
	}

	info := metainfo.Info{PieceLength: 16 << 10}
	if err := info.BuildFromFilePath(root); err != nil {
		t.Fatal(err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := &metainfo.MetaInfo{InfoBytes: infoBytes}

	cc := torrent.NewDefaultClientConfig()
	cc.DataDir = dir
	cc.NoDHT = true
	cc.DisableTrackers = true
	cc.DisablePEX = true
	cc.NoDefaultPortForwarding = true
	cc.ListenPort = 0
	cc.DefaultStorage = storage.NewFile(dir)

	cl, err := torrent.NewClient(cc)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	tor, err := cl.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-tor.GotInfo():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for torrent info")
	}

	srv, err := Start(tor, false)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	if !strings.HasSuffix(srv.VideoFile().DisplayPath(), "BigBuck.1080p.mkv") {
		t.Fatalf("picked wrong video file: %s", srv.VideoFile().DisplayPath())
	}
	if srv.SubtitleURL() == "" {
		t.Fatal("expected subtitle URL to be discovered")
	}

	// Verify HTTP Range request (simulating a seek in mpv/IINA).
	req, _ := http.NewRequest(http.MethodGet, srv.URL(), nil)
	req.Header.Set("Range", "bytes=1024-2047")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("range request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", resp.StatusCode)
	}
	if !bytes.Equal(body, videoData[1024:2048]) {
		t.Fatalf("range payload mismatch: got %d bytes", len(body))
	}

	// Verify subtitle fetch.
	subResp, err := http.Get(srv.SubtitleURL())
	if err != nil {
		t.Fatalf("subtitle request failed: %v", err)
	}
	gotSub, _ := io.ReadAll(subResp.Body)
	subResp.Body.Close()
	if !bytes.Equal(gotSub, subData) {
		t.Fatalf("subtitle mismatch: %q", string(gotSub))
	}

	// Verify browser-native WebVTT conversion endpoint.
	vttResp, err := http.Get(srv.WebVTTURL())
	if err != nil {
		t.Fatalf("webvtt request failed: %v", err)
	}
	gotVTT, _ := io.ReadAll(vttResp.Body)
	vttResp.Body.Close()
	if !strings.HasPrefix(string(gotVTT), "WEBVTT") || !strings.Contains(string(gotVTT), "00:00:01.000 --> 00:00:02.000") {
		t.Fatalf("unexpected WebVTT output: %q", string(gotVTT))
	}
}

func TestLiveFFmpegMKVRemux(t *testing.T) {
	ff := FindFFmpeg()
	if ff == "" {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "clip.mkv")
	cmd := exec.Command(ff,
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo:d=1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "ac3", "-shortest", mkvPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate test mkv: %v (%s)", err, string(out))
	}

	info := metainfo.Info{PieceLength: 16 << 10}
	if err := info.BuildFromFilePath(mkvPath); err != nil {
		t.Fatal(err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := &metainfo.MetaInfo{InfoBytes: infoBytes}

	cc := torrent.NewDefaultClientConfig()
	cc.DataDir = dir
	cc.NoDHT = true
	cc.DisableTrackers = true
	cc.DisablePEX = true
	cc.NoDefaultPortForwarding = true
	cc.ListenPort = 0
	cc.DefaultStorage = storage.NewFile(dir)

	cl, err := torrent.NewClient(cc)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	tor, err := cl.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	<-tor.GotInfo()

	srv, err := Start(tor, false)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	if !srv.HasFFmpeg() || !srv.NeedsRemux() {
		t.Fatalf("HasFFmpeg=%v NeedsRemux=%v, want both true", srv.HasFFmpeg(), srv.NeedsRemux())
	}

	resp, err := http.Get(srv.RemuxURL())
	if err != nil {
		t.Fatalf("GET remux failed: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("remux status=%d err=%v", resp.StatusCode, err)
	}
	if !bytes.Contains(body, []byte("ftyp")) || !bytes.Contains(body, []byte("moov")) || !bytes.Contains(body, []byte("moof")) {
		t.Fatalf("remux output (%d bytes) missing fragmented MP4 atoms (ftyp/moov/moof)", len(body))
	}
}
