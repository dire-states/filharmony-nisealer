// Package bundle is commit.json: everything a ProveCommitSectorsNI message
// needs about one sector sealed with a non-interactive PoRep. The sealer
// writes it next to the sealed files; the commit tool reads it on the miner's
// host.
package bundle

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/filecoin-project/go-address"
	commcid "github.com/filecoin-project/go-fil-commcid"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"
	"github.com/ipfs/go-cid"

	"github.com/dire-states/filharmony-common/store"
)

// Version is the bundle format.
const Version = 1

// FileName is the bundle's name in a sector directory.
const FileName = "commit.json"

// commitMargin keeps a commit from racing the ticket's expiry.
const commitMargin = 100

// Bundle is commit.json.
type Bundle struct {
	V            int                     `json:"v"`
	Network      string                  `json:"network"`
	Miner        string                  `json:"miner"` // t0…
	SectorNumber abi.SectorNumber        `json:"sector_number"`
	SealProof    abi.RegisteredSealProof `json:"seal_proof"`
	CommR        string                  `json:"comm_r"` // hex
	SealedCID    string                  `json:"sealed_cid"`
	Ticket       string                  `json:"ticket"` // hex
	// SealRandEpoch is the epoch the ticket was drawn at. The chain takes
	// the commit until CommitBefore.
	SealRandEpoch abi.ChainEpoch `json:"seal_rand_epoch"`
	CommitBefore  abi.ChainEpoch `json:"commit_before_epoch"`
	// Proof is the SnarkPack aggregate of the sector's porep, base64.
	Proof     string    `json:"proof"`
	CreatedAt time.Time `json:"created_at"`
}

// CommitBefore is the epoch by which a sector whose ticket was drawn at
// ticketEpoch must be committed.
func CommitBefore(ticketEpoch abi.ChainEpoch) abi.ChainEpoch {
	return ticketEpoch + miner.MaxProveCommitNiLookback - commitMargin
}

// SealedCID is the chain's CID of a hex CommR.
func SealedCID(commR string) (cid.Cid, error) {
	b, err := hex.DecodeString(commR)
	if err != nil || len(b) != 32 {
		return cid.Undef, fmt.Errorf("comm_r %q is not 32 bytes of hex", commR)
	}
	return commcid.ReplicaCommitmentV1ToCID(b)
}

// Parsed is a checked bundle with its fields decoded.
type Parsed struct {
	*Bundle
	MinerAddr address.Address
	Sealed    cid.Cid
	ProofRaw  []byte
}

// Check validates the bundle and decodes its fields.
func (b *Bundle) Check() (*Parsed, error) {
	if b.V != Version {
		return nil, fmt.Errorf("bundle version %d, want %d", b.V, Version)
	}
	if !b.SealProof.IsNonInteractive() {
		return nil, fmt.Errorf("seal proof %d is not a non-interactive PoRep type (15..19)", b.SealProof)
	}
	maddr, err := address.NewFromString(b.Miner)
	if err != nil || maddr.Protocol() != address.ID {
		return nil, fmt.Errorf("miner %q is not an ID address", b.Miner)
	}
	sealed, err := SealedCID(b.CommR)
	if err != nil {
		return nil, err
	}
	if b.SealedCID != sealed.String() {
		return nil, fmt.Errorf("sealed_cid %s does not belong to comm_r %s", b.SealedCID, b.CommR)
	}
	if t, err := hex.DecodeString(b.Ticket); err != nil || len(t) != 32 {
		return nil, errors.New("ticket is not 32 bytes of hex")
	}
	if b.SealRandEpoch < 0 {
		return nil, fmt.Errorf("seal_rand_epoch %d is negative", b.SealRandEpoch)
	}
	proof, err := base64.StdEncoding.DecodeString(b.Proof)
	if err != nil || len(proof) == 0 {
		return nil, errors.New("proof is not base64, or empty")
	}
	return &Parsed{Bundle: b, MinerAddr: maddr, Sealed: sealed, ProofRaw: proof}, nil
}

// Read loads and checks the bundle at path.
func Read(path string) (*Parsed, error) {
	var b Bundle
	if err := store.ReadJSON(path, &b); err != nil {
		return nil, err
	}
	p, err := b.Check()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}

// Write checks b and writes it to path.
func Write(path string, b *Bundle) error {
	if _, err := b.Check(); err != nil {
		return err
	}
	return store.WriteJSON(path, b)
}
