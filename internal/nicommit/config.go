// Package nicommit commits one sector sealed by filharmony-nisealer: it checks
// the sealed files where Window PoSt will look for them and sends
// ProveCommitSectorsNI from the bundle (commit.json).
package nicommit

import (
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"strings"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/builtin"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"

	"github.com/dire-states/filharmony-common/config"
)

// Config is nicommit.toml. Relative paths resolve against the file's directory.
type Config struct {
	// StateDir holds one record per committed sector (so a second run waits
	// for the first run's message instead of sending another), jobs/ and
	// nicommit.lock.
	StateDir string `toml:"state_dir"`
	// ProvingDeadline is the Window PoSt deadline new sectors go into unless
	// the command line names one.
	ProvingDeadline *uint64 `toml:"proving_deadline"`

	Node    config.Node   `toml:"node"`
	Miner   MinerConfig   `toml:"miner"`
	Storage StorageConfig `toml:"storage"`
	// Tasks adds variables to the fm-* tasks' environment (GPU settings).
	Tasks  config.Tasks `toml:"tasks"`
	Limits LimitsConfig `toml:"limits"`
	Wait   config.Wait  `toml:"wait"`
	WdPoSt WdPoStConfig `toml:"wdpost"`

	actor     address.Address
	maxPledge *big.Int
	maxFee    *big.Int
}

type MinerConfig struct {
	Actor string `toml:"actor"` // t0…
}

// StorageConfig says where the copied sectors are: the same directories
// wdpost and winpost search.
type StorageConfig struct {
	SectorsDirs []string `toml:"sectors_dirs"`
	BinDir      string   `toml:"bin_dir"`
	ParamsDir   string   `toml:"params_dir"`
	ParentsDir  string   `toml:"parents_dir"`
}

// LimitsConfig caps what a commit may spend. Amounts are FIL.
type LimitsConfig struct {
	MaxPledgeFIL       string `toml:"max_pledge_fil"` // per sector, sent with the commit
	MaxFeeFIL          string `toml:"max_fee_fil"`    // per message
	SectorLifetimeDays int64  `toml:"sector_lifetime_days"`
}

// WdPoStConfig is the wdpost daemon that must be proving before a new sector
// is committed.
type WdPoStConfig struct {
	URL       string `toml:"url"`
	TokenFile string `toml:"token_file"`
	// AllowLANHTTP permits plain http to a private address, as [node] does.
	// The token then crosses that LAN in clear.
	AllowLANHTTP bool `toml:"allow_lan_http"`
}

// maxLifetimeDays is the longest sector lifetime a commit can ask for: a day
// under the chain's maximum, as the lifetime counts from the epoch the
// commit lands in.
const maxLifetimeDays = int64(miner.MaxSectorExpirationExtension/builtin.EpochsInDay) - 1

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
	if err := c.Node.Check(base); err != nil {
		return nil, err
	}
	if err := config.Required("state_dir", c.StateDir, "miner.actor", c.Miner.Actor, "storage.bin_dir", c.Storage.BinDir,
		"storage.params_dir", c.Storage.ParamsDir, "wdpost.url", c.WdPoSt.URL, "wdpost.token_file", c.WdPoSt.TokenFile); err != nil {
		return nil, err
	}
	if len(c.Storage.SectorsDirs) == 0 {
		return nil, errors.New("missing required keys: storage.sectors_dirs")
	}
	ps := []*string{&c.StateDir, &c.Storage.BinDir, &c.Storage.ParamsDir, &c.Storage.ParentsDir, &c.WdPoSt.TokenFile}
	for i := range c.Storage.SectorsDirs {
		ps = append(ps, &c.Storage.SectorsDirs[i])
	}
	if err := config.Paths(base, ps...); err != nil {
		return nil, err
	}
	if c.Storage.ParentsDir == "" {
		c.Storage.ParentsDir = filepath.Join(c.StateDir, "parents")
	}
	if p, ok := strings.CutPrefix(c.WdPoSt.URL, "unix://"); ok {
		if err := config.Paths(base, &p); err != nil {
			return nil, err
		}
		c.WdPoSt.URL = "unix://" + p
	} else if err := config.CheckAPIURL(c.WdPoSt.URL, c.WdPoSt.AllowLANHTTP); err != nil {
		return nil, fmt.Errorf("wdpost.url: %w", err)
	}
	var err error
	if c.actor, err = config.Actor("miner.actor", c.Miner.Actor); err != nil {
		return nil, err
	}
	if c.Limits.SectorLifetimeDays == 0 {
		c.Limits.SectorLifetimeDays = 540
	}
	// A day above the chain's minimum of 180: the lifetime counts from the
	// epoch the commit lands in, which is after the one it is computed at.
	if c.Limits.SectorLifetimeDays < 181 {
		return nil, errors.New("limits.sector_lifetime_days: must be at least 181 (the minimum sector lifetime is 180 days)")
	}
	if c.Limits.SectorLifetimeDays > maxLifetimeDays {
		return nil, fmt.Errorf("limits.sector_lifetime_days: %d is more than a commit can ask for (%d days)", c.Limits.SectorLifetimeDays, maxLifetimeDays)
	}
	if c.maxPledge, err = config.FIL("limits.max_pledge_fil", c.Limits.MaxPledgeFIL, "1"); err != nil {
		return nil, err
	}
	if c.maxFee, err = config.FIL("limits.max_fee_fil", c.Limits.MaxFeeFIL, "0.1"); err != nil {
		return nil, err
	}
	if _, err := c.Wait.Check(); err != nil {
		return nil, err
	}
	return &c, nil
}
