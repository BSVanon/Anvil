package chainnet

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/fsutil"
)

// MarkerFile is the data-dir file that records a testnet node's network. A
// mainnet data dir has none: a data dir without it is mainnet, as a mesh
// peer that sends no network is, so a mainnet node's data dir is unchanged.
const MarkerFile = "network"

// ErrDataDirNetwork is the fixed refusal to start on a data dir that holds
// another network's data.
var ErrDataDirNetwork = errclass.Fixed("the data dir holds another network's data; use a fresh data dir for this network")

// ErrDataDirMarker is the fixed refusal for a network marker that cannot be
// read or written, or names no network. It names the usual fix: the marker
// is written 0600 by whoever first starts the node, so a first start as root
// leaves it, and the header store and wallet that start creates, root-owned,
// and the daemon user cannot read them.
var ErrDataDirMarker = errclass.Fixed("the data dir's network record cannot be read or written, or names no network; " +
	"the data dir's \"network\" file must name the network, and the whole data dir must be owned by the user the node runs as: run chown -R anvil on the data dir")

// chainState lists data-dir entries that only a node that has run holds: its
// header store and its wallet.
var chainState = []string{"headers", "wallet.db"}

// CheckDataDir refuses a data dir that holds another network's data, and on
// a testnet node's first start (record is true) records testnet in it. A
// data dir records testnet when it has the marker file; without it, a data
// dir holding chain state is mainnet's, and an empty one is new. A mainnet
// node never writes the marker.
func CheckDataDir(dataDir string, n Network, record bool) error {
	path := filepath.Join(dataDir, MarkerFile)
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		recorded, parseErr := Parse(strings.TrimSpace(string(raw)))
		if parseErr != nil || strings.TrimSpace(string(raw)) == "" {
			return ErrDataDirMarker
		}
		if recorded != n {
			return ErrDataDirNetwork
		}
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return ErrDataDirMarker
	}
	if n == Mainnet {
		return nil
	}
	for _, name := range chainState {
		if _, statErr := os.Lstat(filepath.Join(dataDir, name)); statErr == nil {
			return ErrDataDirNetwork
		}
	}
	if !record {
		return nil
	}
	return writeMarker(dataDir, path, n)
}

func writeMarker(dataDir, path string, n Network) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return ErrDataDirMarker
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(string(n)+"\n"), 0o600); err != nil {
		return ErrDataDirMarker
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return ErrDataDirMarker
	}
	_ = fsutil.SyncDir(dataDir)
	return nil
}
