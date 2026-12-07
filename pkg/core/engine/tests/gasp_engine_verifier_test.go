package engine_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
)

// Engine.Verifier replaces spv.Verify in Submit. GASP graph validation must
// apply the same rule, or a host admits a transaction when it is submitted and
// refuses the same transaction when a peer syncs it. Here the transaction is
// overlay-only (a non-final input and a far-future lock time), which spv.Verify
// refuses and the host's Verifier accepts.

const verifierTopic = "tm_test"

type verifierRemote struct{ parent, child *transaction.Transaction }

func (r verifierRemote) GetInitialResponse(context.Context, *gasp.InitialRequest) (*gasp.InitialResponse, error) {
	return &gasp.InitialResponse{UTXOList: []*gasp.Output{{Txid: *r.child.TxID(), OutputIndex: 0, Score: 1}}}, nil
}

func (r verifierRemote) GetInitialReply(context.Context, *gasp.InitialResponse) (*gasp.InitialReply, error) {
	return &gasp.InitialReply{}, nil
}

func (r verifierRemote) RequestNode(_ context.Context, graphID, outpoint *transaction.Outpoint, _ bool) (*gasp.Node, error) {
	if outpoint.Txid == *r.child.TxID() {
		return &gasp.Node{GraphID: graphID, RawTx: r.child.Bytes(), OutputIndex: outpoint.Index}, nil
	}
	return &gasp.Node{GraphID: graphID, RawTx: r.parent.Bytes(), OutputIndex: outpoint.Index, Proof: r.parent.MerklePath.Bytes()}, nil
}

func (r verifierRemote) SubmitNode(context.Context, *gasp.Node) (*gasp.NodeResponse, error) {
	return &gasp.NodeResponse{}, nil
}

func overlayOnlyChild(t *testing.T) (parent, child *transaction.Transaction) {
	t.Helper()
	opTrue := script.NewFromBytes([]byte{script.OpTRUE})
	parent = transaction.NewTransaction()
	parent.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: opTrue})
	isTxid := true
	parent.MerklePath = transaction.NewMerklePath(800, [][]*transaction.PathElement{{
		{Offset: 0, Hash: parent.TxID(), Txid: &isTxid},
	}})
	child = transaction.NewTransaction()
	child.AddInput(&transaction.TransactionInput{
		SourceTXID:       parent.TxID(),
		SourceTxOutIndex: 0,
		UnlockingScript:  script.NewFromBytes(nil),
		SequenceNumber:   0,
	})
	child.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: opTrue})
	child.LockTime = 4102444800
	return parent, child
}

func syncWithVerifier(t *testing.T, verifier func(context.Context, *transaction.Transaction, *chainhash.Hash) error) (inserted []chainhash.Hash, child *transaction.Transaction, err error) {
	t.Helper()
	parent, child := overlayOnlyChild(t)
	var mu sync.Mutex
	storage := fakeStorage{
		findOutputFunc: func(context.Context, *transaction.Outpoint, *string, *bool, bool) (*engine.Output, error) {
			return nil, nil //nolint:nilnil // Storage reports an unknown output as (nil, nil)
		},
		findOutputsFunc: func(_ context.Context, outpoints []*transaction.Outpoint, _ string, _ *bool, _ bool) ([]*engine.Output, error) {
			return make([]*engine.Output, len(outpoints)), nil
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
		findUTXOsForTopicFunc:        func(context.Context, string, float64, uint32, bool) ([]*engine.Output, error) { return nil, nil },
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
		Managers: map[string]engine.TopicManager{verifierTopic: admitAll},
		Storage:  storage,
		ChainTracker: fakeChainTracker{
			isValidRootForHeight: func(context.Context, *chainhash.Hash, uint32) (bool, error) { return true, nil },
		},
	})
	eng.Verifier = verifier
	err = gasp.NewGASP(gasp.Params{
		Storage:        engine.NewOverlayGASPStorage(verifierTopic, eng, nil),
		Remote:         verifierRemote{parent: parent, child: child},
		Unidirectional: true,
		Topic:          verifierTopic,
	}).Sync(context.Background(), "peer", 100)
	return inserted, child, err
}

// recordingVerifier is a host Verifier that records the transactions it is
// asked about and answers with err.
type recordingVerifier struct {
	mu   sync.Mutex
	seen []chainhash.Hash
	err  error
}

func (v *recordingVerifier) verify(_ context.Context, _ *transaction.Transaction, txid *chainhash.Hash) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.seen = append(v.seen, *txid)
	return v.err
}

func TestGASPSyncGraphRootVerification(t *testing.T) {
	errRefused := errors.New("refused by the host verifier") //nolint:err113 // test sentinel

	tests := []struct {
		name         string
		verifier     *recordingVerifier // nil: the engine has no Verifier
		wantErr      error
		wantAdmitted bool
	}{
		{
			name:         "host Verifier accepts: the root is checked by it and admitted",
			verifier:     &recordingVerifier{},
			wantAdmitted: true,
		},
		{
			name:     "host Verifier rejects: refused with its error",
			verifier: &recordingVerifier{err: errRefused},
			wantErr:  errRefused,
		},
		{
			name:    "no Verifier: spv.Verify refuses the non-final transaction as before",
			wantErr: spv.ErrNonFinalTransaction,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var verifier func(context.Context, *transaction.Transaction, *chainhash.Hash) error
			if tt.verifier != nil {
				verifier = tt.verifier.verify
			}

			inserted, child, err := syncWithVerifier(t, verifier)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tt.verifier != nil {
				require.Contains(t, tt.verifier.seen, *child.TxID(), "the graph root must be checked by the host's Verifier")
			}
			if tt.wantAdmitted {
				require.Contains(t, inserted, *child.TxID())
			} else {
				require.NotContains(t, inserted, *child.TxID())
			}
		})
	}
}
