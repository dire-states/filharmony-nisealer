package nisealer

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/abi"

	"github.com/dire-states/filharmony-common/config"
)

// Config is nisealer.toml. Relative paths resolve against the file's directory.
type Config struct {
	// Name identifies this sealer in /v1/status.
	Name string `toml:"name"`
	// Network is the chain the sectors are sealed for. It may be left out
	// when [node] is set, which names it too.
	Network string `toml:"network"`
	// SectorNumbers is the range this sealer allocates from, "a-b"
	// inclusive. It must not overlap any other sealer's of the miner.
	SectorNumbers string `toml:"sector_numbers"`

	Miner   MinerConfig   `toml:"miner"`
	Storage StorageConfig `toml:"storage"`
	// Tasks adds variables to the fm-* tasks' environment (GPU settings).
	Tasks   config.Tasks   `toml:"tasks"`
	Limits  LimitsConfig   `toml:"limits"`
	Control config.Control `toml:"control"`
	// Node is optional and only read: it draws seal tickets and tells which
	// sector numbers the chain has allocated. Without it every sector is
	// created with a ticket from elsewhere.
	Node *config.Node `toml:"node"`

	actor            address.Address
	rangeLo, rangeHi abi.SectorNumber
}

// MinerConfig names the miner the sectors are sealed for, and their type.
type MinerConfig struct {
	// Actor is the miner actor (t0…). It goes into every replica: a sector
	// sealed for one miner can't be committed by another.
	Actor string `toml:"actor"`
	// SealProof is the chain's seal proof number: 15..19 are
	// StackedDrg*V1_2_Feat_NiPoRep (2KiB, 8MiB, 512MiB, 32GiB, 64GiB).
	SealProof abi.RegisteredSealProof `toml:"seal_proof"`
}

// StorageConfig locates the data dir and the task binaries.
type StorageConfig struct {
	// DataDir holds sectors/<n>/ (sealed, cache, commit.json, …), jobs/ and
	// nisealer.lock.
	DataDir    string `toml:"data_dir"`
	BinDir     string `toml:"bin_dir"`
	ParamsDir  string `toml:"params_dir"`
	ParentsDir string `toml:"parents_dir"`
}

// LimitsConfig bounds what the sealer keeps on disk.
type LimitsConfig struct {
	MaxSectors int `toml:"max_sectors"` // live local sectors
}

// DefaultListen is where the control protocol listens unless configured.
const DefaultListen = "127.0.0.1:8712"

// LoadConfig reads and validates the config at path.
func LoadConfig(path string) (*Config, error) {
	c, err := loadConfig(path)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

func loadConfig(path string) (*Config, error) {
	var c Config
	if err := config.Decode(path, &c); err != nil {
		return nil, err
	}
	if err := c.Tasks.Check(); err != nil {
		return nil, err
	}
	base := filepath.Dir(path)
	if c.Node != nil {
		if err := c.Node.Check(base); err != nil {
			return nil, err
		}
		if c.Network == "" {
			c.Network = c.Node.Network
		}
		if c.Network != c.Node.Network {
			return nil, fmt.Errorf("network is %q but node.network is %q", c.Network, c.Node.Network)
		}
	}
	if err := config.Required("name", c.Name, "network", c.Network, "sector_numbers", c.SectorNumbers, "miner.actor", c.Miner.Actor,
		"storage.data_dir", c.Storage.DataDir, "storage.bin_dir", c.Storage.BinDir, "storage.params_dir", c.Storage.ParamsDir); err != nil {
		return nil, err
	}
	// Addresses print with the network's prefix, also without a [node].
	if c.Network == "mainnet" {
		address.CurrentNetwork = address.Mainnet
	} else {
		address.CurrentNetwork = address.Testnet
	}
	if c.Miner.SealProof == 0 {
		return nil, errors.New("missing required keys: miner.seal_proof")
	}
	if !c.Miner.SealProof.IsNonInteractive() {
		return nil, fmt.Errorf("miner.seal_proof: %d is not a StackedDrg*V1_2_Feat_NiPoRep proof (15..19)", c.Miner.SealProof)
	}
	var err error
	if c.rangeLo, c.rangeHi, err = parseRange(c.SectorNumbers); err != nil {
		return nil, fmt.Errorf("sector_numbers: %w", err)
	}
	if err := config.Paths(base, &c.Storage.DataDir, &c.Storage.BinDir, &c.Storage.ParamsDir, &c.Storage.ParentsDir); err != nil {
		return nil, err
	}
	if c.Storage.ParentsDir == "" {
		c.Storage.ParentsDir = filepath.Join(c.Storage.DataDir, "parents")
	}
	if err := c.Control.Check(base, DefaultListen); err != nil {
		return nil, err
	}
	if c.actor, err = config.Actor("miner.actor", c.Miner.Actor); err != nil {
		return nil, err
	}
	if c.Limits.MaxSectors == 0 {
		c.Limits.MaxSectors = 4
	}
	if c.Limits.MaxSectors < 0 {
		return nil, errors.New("limits.max_sectors: must be at least 1")
	}
	return &c, nil
}

// parseRange parses "a-b" (inclusive, a <= b).
func parseRange(s string) (abi.SectorNumber, abi.SectorNumber, error) {
	a, b, ok := strings.Cut(strings.TrimSpace(s), "-")
	if !ok {
		return 0, 0, fmt.Errorf("%q is not a range such as \"100000-199999\"", s)
	}
	lo, err1 := strconv.ParseUint(strings.TrimSpace(a), 10, 64)
	hi, err2 := strconv.ParseUint(strings.TrimSpace(b), 10, 64)
	if err1 != nil || err2 != nil || lo > hi {
		return 0, 0, fmt.Errorf("%q is not a range such as \"100000-199999\"", s)
	}
	return abi.SectorNumber(lo), abi.SectorNumber(hi), nil
}
