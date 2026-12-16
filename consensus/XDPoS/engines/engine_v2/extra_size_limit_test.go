// Copyright (c) 2026 XDC Network
// Both V2 extra decoders refuse an extra field longer than MaxV2ExtraSize
// (200 KiB, 204,800 bytes), and the header sanity check lets a header at that
// cap through.
//
// Run: go test ./consensus/XDPoS/engines/engine_v2/ -run TestV2ExtraSizeLimit -count=1

package engine_v2

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/consensus/XDPoS/utils"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
)

// extraOfLen returns a valid V2 extra field of exactly n bytes: the version
// byte plus an RLP list whose last item is a padded signature slice.
func extraOfLen(t *testing.T, n int) []byte {
	t.Helper()
	build := func(pad int) []byte {
		qc := &types.QuorumCert{
			ProposedBlockInfo: &types.BlockInfo{Number: big.NewInt(1)},
			Signatures:        []types.Signature{make([]byte, pad)},
		}
		b, err := rlp.EncodeToBytes(&types.ExtraFields_v2{Round: 1, QuorumCert: qc})
		if err != nil {
			t.Fatal(err)
		}
		return append([]byte{2}, b...)
	}
	// The encoded length grows with the padding; find the padding that gives n.
	for pad := n - 200; pad <= n; pad++ {
		if pad < 0 {
			continue
		}
		if b := build(pad); len(b) == n {
			return b
		}
	}
	t.Fatalf("no padding gives %d bytes", n)
	return nil
}

func TestV2ExtraSizeLimit(t *testing.T) {
	if utils.MaxV2ExtraSize != 204800 {
		t.Fatalf("MaxV2ExtraSize = %d, want 204800 (200 KiB)", utils.MaxV2ExtraSize)
	}
	if types.MaxHeaderExtraSize < utils.MaxV2ExtraSize {
		t.Fatalf("header sanity cap %d is below the V2 extra cap %d", types.MaxHeaderExtraSize, utils.MaxV2ExtraSize)
	}
	for _, tc := range []struct {
		size    int
		wantErr bool
	}{
		{utils.MaxV2ExtraSize, false},
		{utils.MaxV2ExtraSize + 1, true},
		{20*1024 + 1, false}, // over the classical cap: a QC of 7 hybrid signatures
	} {
		extra := extraOfLen(t, tc.size)

		var decoded types.ExtraFields_v2
		if err := DecodeExtraFields(extra, &decoded); (err != nil) != tc.wantErr {
			t.Errorf("DecodeExtraFields(%d bytes): err = %v, want error %v", tc.size, err, tc.wantErr)
		}
		var viaUtils types.ExtraFields_v2
		if err := utils.DecodeBytesExtraFields(extra, &viaUtils); (err != nil) != tc.wantErr {
			t.Errorf("DecodeBytesExtraFields(%d bytes): err = %v, want error %v", tc.size, err, tc.wantErr)
		}
		if err := (&types.Header{Number: big.NewInt(1), Difficulty: big.NewInt(1), Extra: extra}).SanityCheck(); (err != nil) != (tc.size > types.MaxHeaderExtraSize) {
			t.Errorf("SanityCheck(%d-byte extra): err = %v", tc.size, err)
		}
	}
}

// TestV2ExtraHybridQC: a V2 extra field holding a QC of 7 hybrid ML-DSA-65
// signatures (65 + 3,309 bytes each) is over 20 KiB and decodes; 60 fit the
// cap and 61 do not.
func TestV2ExtraHybridQC(t *testing.T) {
	const hybridSig = 65 + 3309
	extraOf := func(n int) []byte {
		sigs := make([]types.Signature, n)
		for i := range sigs {
			sigs[i] = make([]byte, hybridSig)
		}
		qc := &types.QuorumCert{
			ProposedBlockInfo: &types.BlockInfo{Hash: [32]byte{7}, Round: types.Round(^uint64(0)), Number: new(big.Int).SetUint64(^uint64(0))},
			Signatures:        sigs,
			GapNumber:         ^uint64(0),
		}
		b, err := rlp.EncodeToBytes(&types.ExtraFields_v2{Round: types.Round(^uint64(0)), QuorumCert: qc})
		if err != nil {
			t.Fatal(err)
		}
		return append([]byte{2}, b...)
	}
	for _, tc := range []struct {
		sigs    int
		wantErr bool
	}{{7, false}, {60, false}, {61, true}} {
		extra := extraOf(tc.sigs)
		if tc.sigs == 7 && len(extra) <= 20*1024 {
			t.Fatalf("7 hybrid signatures: %d bytes, want over 20 KiB", len(extra))
		}
		var decoded types.ExtraFields_v2
		if err := DecodeExtraFields(extra, &decoded); (err != nil) != tc.wantErr {
			t.Errorf("%d hybrid signatures (%d bytes): err = %v, want error %v", tc.sigs, len(extra), err, tc.wantErr)
		}
	}
}
