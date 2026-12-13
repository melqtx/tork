package session

import (
	"context"
	"runtime"
	"testing"
)

func TestDaemonUnixAPI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket API is unix-only")
	}
	dir := t.TempDir()
	var dlLim, ulLim int64
	stop, err := StartAPI(dir, APIHandlers{
		Status: func() APIStatus {
			return APIStatus{
				PID:           1234,
				DownloadDir:   "/tmp/dl",
				DownloadLimit: dlLim,
				UploadLimit:   ulLim,
				Downloads: []APIDownload{
					{Hash: "0123456789abcdef", Name: "Ubuntu.iso", State: "downloading", Progress: 0.5},
				},
			}
		},
		Limits: func(req APILimitsRequest) (APILimitsResponse, error) {
			if req.DownloadBps != nil {
				dlLim = *req.DownloadBps
			}
			if req.UploadBps != nil {
				ulLim = *req.UploadBps
			}
			return APILimitsResponse{DownloadBps: dlLim, UploadBps: ulLim}, nil
		},
		Pause: func(req APIActionRequest) (APIActionResponse, error) {
			return APIActionResponse{Affected: 1, Message: "paused " + req.Hash}, nil
		},
	})
	if err != nil {
		t.Fatalf("StartAPI failed: %v", err)
	}
	defer stop()

	cl := NewAPIClient(dir)
	ctx := context.Background()
	if !cl.Available(ctx) {
		t.Fatal("expected API client to report available")
	}

	dl := int64(5 << 20)
	ul := int64(1 << 20)
	limResp, err := cl.Limits(ctx, APILimitsRequest{DownloadBps: &dl, UploadBps: &ul})
	if err != nil || limResp.DownloadBps != dl || limResp.UploadBps != ul {
		t.Fatalf("Limits = %+v, err=%v", limResp, err)
	}

	st, err := cl.Status(ctx)
	if err != nil || st.PID != 1234 || len(st.Downloads) != 1 || st.DownloadLimit != dl {
		t.Fatalf("Status = %+v, err=%v", st, err)
	}

	pResp, err := cl.Pause(ctx, APIActionRequest{Hash: "012345"})
	if err != nil || pResp.Affected != 1 {
		t.Fatalf("Pause = %+v, err=%v", pResp, err)
	}
}
