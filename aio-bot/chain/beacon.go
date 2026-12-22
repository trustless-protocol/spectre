package chain

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// BeaconClient reads the few beacon API endpoints the checks need.
type BeaconClient struct {
	URL  string
	HTTP *http.Client

	specMu         sync.Mutex
	secondsPerSlot uint64
	slotsPerEpoch  uint64
}

func (b *BeaconClient) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.URL+path, nil)
	if err != nil {
		return fmt.Errorf("beacon %s: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := b.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("beacon %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("beacon %s: %s: %s", path, resp.Status, body)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("beacon %s: decode: %w", path, err)
	}
	return nil
}

// HeadSlot is the slot of the beacon head.
func (b *BeaconClient) HeadSlot(ctx context.Context) (uint64, error) {
	var out struct {
		Data struct {
			Header struct {
				Message struct {
					Slot string `json:"slot"`
				} `json:"message"`
			} `json:"header"`
		} `json:"data"`
	}
	if err := b.get(ctx, "/eth/v1/beacon/headers/head", &out); err != nil {
		return 0, err
	}
	return parseUint("head slot", out.Data.Header.Message.Slot)
}

// FinalizedEpoch is the head state's finalized checkpoint epoch.
func (b *BeaconClient) FinalizedEpoch(ctx context.Context) (uint64, error) {
	var out struct {
		Data struct {
			Finalized struct {
				Epoch string `json:"epoch"`
			} `json:"finalized"`
		} `json:"data"`
	}
	if err := b.get(ctx, "/eth/v1/beacon/states/head/finality_checkpoints", &out); err != nil {
		return 0, err
	}
	return parseUint("finalized epoch", out.Data.Finalized.Epoch)
}

// Spec returns SECONDS_PER_SLOT and SLOTS_PER_EPOCH, read once.
func (b *BeaconClient) Spec(ctx context.Context) (secondsPerSlot, slotsPerEpoch uint64, err error) {
	b.specMu.Lock()
	defer b.specMu.Unlock()
	if b.secondsPerSlot != 0 {
		return b.secondsPerSlot, b.slotsPerEpoch, nil
	}
	var out struct {
		Data map[string]any `json:"data"`
	}
	if err := b.get(ctx, "/eth/v1/config/spec", &out); err != nil {
		return 0, 0, err
	}
	sps, err := parseUint("SECONDS_PER_SLOT", fmt.Sprint(out.Data["SECONDS_PER_SLOT"]))
	if err != nil {
		return 0, 0, err
	}
	spe, err := parseUint("SLOTS_PER_EPOCH", fmt.Sprint(out.Data["SLOTS_PER_EPOCH"]))
	if err != nil {
		return 0, 0, err
	}
	if sps == 0 || spe == 0 {
		return 0, 0, fmt.Errorf("beacon spec: zero SECONDS_PER_SLOT or SLOTS_PER_EPOCH")
	}
	b.secondsPerSlot, b.slotsPerEpoch = sps, spe
	return sps, spe, nil
}

// FinalityLag is how far the head slot is past the first slot of the
// finalized epoch, as time.
func FinalityLag(headSlot, finalizedEpoch, slotsPerEpoch, secondsPerSlot uint64) time.Duration {
	finalizedSlot := finalizedEpoch * slotsPerEpoch
	if headSlot <= finalizedSlot {
		return 0
	}
	return time.Duration(headSlot-finalizedSlot) * time.Duration(secondsPerSlot) * time.Second
}

func parseUint(what, s string) (uint64, error) {
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("beacon %s %q: %w", what, s, err)
	}
	return v, nil
}
