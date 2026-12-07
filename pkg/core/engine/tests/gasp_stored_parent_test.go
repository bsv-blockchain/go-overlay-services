package engine_test

import (
	"context"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
)

// A catching-up host syncs an unproven output whose parent it already
// stores (the parent transaction has other outputs that were synced first).
// FindNeededInputs strips the stored parent from the request, so the graph
// must be completed from storage when it is validated and finalized.

const storedParentTopic = "tm_test"

func storedParentFixtures(t *testing.T) (parent, child *transaction.Transaction) {
	t.Helper()
	opTrue := script.NewFromBytes([]byte{script.OpTRUE})
	parent = transaction.NewTransaction()
	parent.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: opTrue})
	parent.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: opTrue})
	isTxid := true
	parent.MerklePath = transaction.NewMerklePath(800, [][]*transaction.PathElement{{
		{Offset: 0, Hash: parent.TxID(), Txid: &isTxid},
	}})

	child = transaction.NewTransaction()
	child.AddInput(&transaction.TransactionInput{
		SourceTXID:       parent.TxID(),
		SourceTxOutIndex: 1,
		UnlockingScript:  script.NewFromBytes(nil),
		SequenceNumber:   transaction.DefaultSequenceNumber,
	})
	child.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: opTrue})
	return parent, child
}

type storedParentRemote struct {
	parent, child *transaction.Transaction
	mu            sync.Mutex
	requested     []transaction.Outpoint
}

func (r *storedParentRemote) GetInitialResponse(context.Context, *gasp.InitialRequest) (*gasp.InitialResponse, error) {
	return &gasp.InitialResponse{UTXOList: []*gasp.Output{{Txid: *r.child.TxID(), OutputIndex: 0, Score: 1}}}, nil
}

func (r *storedParentRemote) GetInitialReply(context.Context, *gasp.InitialResponse) (*gasp.InitialReply, error) {
	return &gasp.InitialReply{}, nil
}

func (r *storedParentRemote) RequestNode(_ context.Context, graphID, outpoint *transaction.Outpoint, _ bool) (*gasp.Node, error) {
	r.mu.Lock()
	r.requested = append(r.requested, *outpoint)
	r.mu.Unlock()
	if outpoint.Txid == *r.child.TxID() {
		return &gasp.Node{GraphID: graphID, RawTx: r.child.Bytes(), OutputIndex: outpoint.Index}, nil
	}
	return &gasp.Node{GraphID: graphID, RawTx: r.parent.Bytes(), OutputIndex: outpoint.Index, Proof: r.parent.MerklePath.Bytes()}, nil
}

func (r *storedParentRemote) SubmitNode(context.Context, *gasp.Node) (*gasp.NodeResponse, error) {
	return &gasp.NodeResponse{}, nil
}

// parentState is what the receiving host holds for the parent before the sync.
type parentState int

const (
	parentUnknown           parentState = iota // not stored: requested from the peer
	parentStored                               // stored with its BEEF
	parentStoredWithoutBEEF                    // stored, but storage returns no BEEF for it
)

type storedParentResult struct {
	parent, child *transaction.Transaction
	inserted      []chainhash.Hash       // txids the engine inserted outputs for
	requested     []transaction.Outpoint // outpoints requested from the peer
	err           error                  // the sync's result
}

// syncStoredParent runs one GASP sync of the child into an engine whose
// storage holds the parent as state says.
func syncStoredParent(t *testing.T, state parentState) storedParentResult {
	t.Helper()
	parent, child := storedParentFixtures(t)
	parentBeef, err := transaction.NewBeefFromTransaction(parent)
	require.NoError(t, err)
	stored := func(outpoint *transaction.Outpoint) *engine.Output {
		if state == parentUnknown || outpoint.Txid != *parent.TxID() {
			return nil
		}
		output := &engine.Output{Outpoint: *outpoint, Topic: storedParentTopic}
		if state == parentStored {
			output.Beef = parentBeef
		}
		return output
	}
	var mu sync.Mutex
	var inserted []chainhash.Hash
	storage := fakeStorage{
		findOutputFunc: func(_ context.Context, outpoint *transaction.Outpoint, _ *string, _ *bool, _ bool) (*engine.Output, error) {
			return stored(outpoint), nil
		},
		findOutputsFunc: func(_ context.Context, outpoints []*transaction.Outpoint, _ string, _ *bool, _ bool) ([]*engine.Output, error) {
			out := make([]*engine.Output, len(outpoints))
			for i, o := range outpoints {
				out[i] = stored(o)
			}
			return out, nil
		},
		doesAppliedTransactionExistFunc: func(context.Context, *overlay.AppliedTransaction) (bool, error) { return false, nil },
		insertOutputsFunc: func(_ context.Context, _ string, txid *chainhash.Hash, _ []uint32, _ []*transaction.Outpoint, _ *transaction.Beef, _ []*chainhash.Hash) error {
			mu.Lock()
			inserted = append(inserted, *txid)
			mu.Unlock()
			return nil
		},
		markUTXOsAsSpentFunc:         func(context.Context, []*transaction.Outpoint, string, *chainhash.Hash) error { return nil },
		insertAppliedTransactionFunc: func(context.Context, *overlay.AppliedTransaction) error { return nil },
		updateConsumedByFunc:         func(context.Context, *transaction.Outpoint, string, []*transaction.Outpoint) error { return nil },
		findUTXOsForTopicFunc: func(context.Context, string, float64, uint32, bool) ([]*engine.Output, error) {
			return nil, nil
		},
	}
	admitAll := fakeManager{
		identifyAdmissibleOutputsFunc: func(_ context.Context, beef *transaction.Beef, txid *chainhash.Hash, previousCoins []uint32) (overlay.AdmittanceInstructions, error) {
			tx := beef.FindTransactionByHash(txid)
			admit := make([]uint32, len(tx.Outputs))
			for i := range admit {
				admit[i] = uint32(i)
			}
			return overlay.AdmittanceInstructions{OutputsToAdmit: admit, CoinsToRetain: previousCoins}, nil
		},
		identifyNeededInputsFunc: func(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
			return nil, nil
		},
	}
	eng := engine.NewEngine(&engine.Config{
		Managers: map[string]engine.TopicManager{storedParentTopic: admitAll},
		Storage:  storage,
		ChainTracker: fakeChainTracker{
			isValidRootForHeight: func(context.Context, *chainhash.Hash, uint32) (bool, error) { return true, nil },
		},
	})
	remote := &storedParentRemote{parent: parent, child: child}
	client := gasp.NewGASP(gasp.Params{
		Storage:        engine.NewOverlayGASPStorage(storedParentTopic, eng, nil),
		Remote:         remote,
		Unidirectional: true,
		Topic:          storedParentTopic,
	})
	err = client.Sync(context.Background(), "peer", 100)
	return storedParentResult{inserted: inserted, requested: remote.requested, parent: parent, child: child, err: err}
}

func TestGASPSyncUnprovenOutputSpendingStoredParent(t *testing.T) {
	tests := []struct {
		name            string
		state           parentState
		wantErr         error
		wantParentAsked bool
		wantAdmitted    bool
	}{
		{
			name:         "parent already stored: admitted from storage without asking the peer",
			state:        parentStored,
			wantAdmitted: true,
		},
		{
			name:            "parent unknown: requested from the peer and admitted",
			state:           parentUnknown,
			wantParentAsked: true,
			wantAdmitted:    true,
		},
		{
			name:    "parent stored without its BEEF: refused as before",
			state:   parentStoredWithoutBEEF,
			wantErr: engine.ErrRequiredInputNodeNotFoundInTempGraph,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := syncStoredParent(t, tt.state)

			if tt.wantErr != nil {
				require.ErrorIs(t, got.err, tt.wantErr)
			} else {
				require.NoError(t, got.err)
			}
			parentOutpoint := transaction.Outpoint{Txid: *got.parent.TxID(), Index: 1}
			if tt.wantParentAsked {
				require.Contains(t, got.requested, parentOutpoint)
			} else {
				require.NotContains(t, got.requested, parentOutpoint)
			}
			if tt.wantAdmitted {
				require.Contains(t, got.inserted, *got.child.TxID())
			} else {
				require.NotContains(t, got.inserted, *got.child.TxID())
			}
		})
	}
}
