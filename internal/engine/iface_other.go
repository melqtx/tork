//go:build !unix

package engine

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/anacrolix/torrent"
)

type interfaceBinding struct{}

func applyInterfaceBinding(_ *torrent.ClientConfig, ifaceName string) (*interfaceBinding, error) {
	if strings.TrimSpace(ifaceName) != "" {
		return nil, fmt.Errorf("torrent_interface %q is supported on Linux and macOS only", ifaceName)
	}
	return nil, nil
}

func (b *interfaceBinding) httpClient(_, _ time.Duration) *http.Client { return nil }

func (b *interfaceBinding) bindClient(_ *torrent.Client) {}
