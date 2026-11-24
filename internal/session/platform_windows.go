//go:build windows

package session

import (
	"errors"
	"net"
	"time"
)

// Windows keeps the existing foreground mode until an authenticated named-pipe
// transport is available. Never expose the transfer controls on a TCP port.
const Supported = false

const ReadyFDEnv = "TORK_READY_FD"

var ErrRunning = errors.New("background sessions are unavailable on Windows")

func Listen(string) (net.Listener, func(), error)              { return nil, nil, ErrRunning }
func dial(string) (net.Conn, error)                            { return nil, ErrRunning }
func Start(string, string, []string) error                     { return ErrRunning }
func StartReady(string, string, []string, time.Duration) error { return ErrRunning }
func SignalReady()                                             {}
