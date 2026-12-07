package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

var (
	errUnexpectedRequest = errors.New("unexpected request")
	errUnexpectedLookup  = errors.New("unexpected lookup")
)

const revocationTopic = "tm_pure_revocation"

// TestPureRevocationIsPropagated reproduces issue 406. A spend that admits no
// replacement output and retains no coin still removes the previously admitted
// output, and that removal must be sent to the other hosts of the topic.
func TestPureRevocationIsPropagated(t *testing.T) {
	ctx := t.Context()
	recorder := newHostRecorder(t)
	sut := newRevocationEngine(recorder, revocationManager{})

	creation := newSingleOutputTx()
	submitRevocationTx(ctx, t, sut, creation)

	spend := newSpendTx(t, creation)
	steak := submitRevocationTx(ctx, t, sut, spend)

	got := steak[revocationTopic]
	require.NotNil(t, got)
	require.Nil(t, got.OutputsToAdmit)
	require.Nil(t, got.CoinsToRetain)
	require.Len(t, got.CoinsRemoved, 1)
	// The first request is the creation. The spend must be the second, because
	// it removes an output previously admitted to this topic.
	require.Equal(t, 2, recorder.Submissions())
}

// TestRetainedOnlySubmissionIsNotPropagated locks the TypeScript relevance rule:
// coins kept in the topic do not by themselves make a submission worth propagating.
func TestRetainedOnlySubmissionIsNotPropagated(t *testing.T) {
	ctx := t.Context()
	recorder := newHostRecorder(t)
	sut := newRevocationEngine(recorder, revocationManager{retain: true})

	creation := newSingleOutputTx()
	submitRevocationTx(ctx, t, sut, creation)

	spend := newSpendTx(t, creation)
	steak := submitRevocationTx(ctx, t, sut, spend)

	got := steak[revocationTopic]
	require.NotNil(t, got)
	require.Nil(t, got.OutputsToAdmit)
	require.Equal(t, []uint32{0}, got.CoinsToRetain)
	require.Empty(t, got.CoinsRemoved)
	require.Equal(t, 1, recorder.Submissions())
}

func submitRevocationTx(ctx context.Context, t *testing.T, sut *engine.Engine, tx *transaction.Transaction) overlay.Steak {
	t.Helper()

	beef, err := tx.AtomicBEEF(false)
	require.NoError(t, err)

	steak, err := sut.Submit(ctx, overlay.TaggedBEEF{Topics: []string{revocationTopic}, Beef: beef}, engine.SubmitModeCurrent, nil)
	require.NoError(t, err)
	return steak
}

func newRevocationEngine(recorder *hostRecorder, manager revocationManager) *engine.Engine {
	sut := engine.NewEngine(&engine.Config{
		Managers:     map[string]engine.TopicManager{revocationTopic: manager},
		Storage:      &revocationStorage{},
		Advertiser:   fakeAdvertiser{},
		SLAPTrackers: []string{recorder.trackerURL},
	})
	sut.Verifier = func(context.Context, *transaction.Transaction, *chainhash.Hash) error {
		return nil
	}
	return sut
}

func newSingleOutputTx() *transaction.Transaction {
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{}})
	return tx
}

func newSpendTx(t *testing.T, creation *transaction.Transaction) *transaction.Transaction {
	t.Helper()

	spend := transaction.NewTransaction()
	spend.AddInputFromTx(creation, 0, nil)
	spend.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &script.Script{}})
	return spend
}

// revocationManager admits output 0 when a transaction creates one. On a spend
// it either retains that coin or admits nothing, which is the pure revocation.
type revocationManager struct {
	retain bool
}

func (m revocationManager) IdentifyAdmissibleOutputs(_ context.Context, _ *transaction.Beef, _ *chainhash.Hash, previousCoins []uint32) (overlay.AdmittanceInstructions, error) {
	if len(previousCoins) != 0 {
		if m.retain {
			return overlay.AdmittanceInstructions{CoinsToRetain: previousCoins}, nil
		}
		return overlay.AdmittanceInstructions{}, nil
	}
	return overlay.AdmittanceInstructions{OutputsToAdmit: []uint32{0}}, nil
}

func (revocationManager) IdentifyNeededInputs(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
	return nil, nil
}

func (revocationManager) GetDocumentation() string { return "" }

func (revocationManager) GetMetaData() *overlay.MetaData {
	return &overlay.MetaData{Name: revocationTopic}
}

// revocationStorage keeps the one output admitted by the creation transaction.
type revocationStorage struct {
	mu     sync.Mutex
	output *engine.Output
}

func (s *revocationStorage) InsertOutputs(_ context.Context, topic string, txid *chainhash.Hash, outputs []uint32, _ []*transaction.Outpoint, _ *transaction.Beef, _ []*chainhash.Hash) error {
	if len(outputs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.output = &engine.Output{Outpoint: transaction.Outpoint{Txid: *txid, Index: outputs[0]}, Topic: topic}
	return nil
}

func (s *revocationStorage) FindOutputs(_ context.Context, outpoints []*transaction.Outpoint, topic string, _ *bool, _ bool) ([]*engine.Output, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	outputs := make([]*engine.Output, len(outpoints))
	for i, outpoint := range outpoints {
		if s.output != nil && s.output.Topic == topic && s.output.Outpoint == *outpoint {
			outputs[i] = s.output
		}
	}
	return outputs, nil
}

func (s *revocationStorage) FindOutput(context.Context, *transaction.Outpoint, *string, *bool, bool) (*engine.Output, error) {
	return nil, engine.ErrNotFound
}

func (*revocationStorage) FindOutputsForTransaction(context.Context, *chainhash.Hash, bool) ([]*engine.Output, error) {
	return nil, nil
}

func (*revocationStorage) FindUTXOsForTopic(context.Context, string, float64, uint32, bool) ([]*engine.Output, error) {
	return nil, nil
}

func (*revocationStorage) DeleteOutput(context.Context, *transaction.Outpoint, string) error {
	return nil
}

func (*revocationStorage) MarkUTXOsAsSpent(context.Context, []*transaction.Outpoint, string, *chainhash.Hash) error {
	return nil
}

func (*revocationStorage) UpdateConsumedBy(context.Context, *transaction.Outpoint, string, []*transaction.Outpoint) error {
	return nil
}

func (*revocationStorage) UpdateTransactionBEEF(context.Context, *chainhash.Hash, *transaction.Beef) error {
	return nil
}

func (*revocationStorage) UpdateOutputBlockHeight(context.Context, *transaction.Outpoint, string, uint32, uint64) error {
	return nil
}

func (*revocationStorage) InsertAppliedTransaction(context.Context, *overlay.AppliedTransaction) error {
	return nil
}

func (*revocationStorage) DoesAppliedTransactionExist(context.Context, *overlay.AppliedTransaction) (bool, error) {
	return false, nil
}

func (*revocationStorage) UpdateLastInteraction(context.Context, string, string, float64) error {
	return nil
}

func (*revocationStorage) GetLastInteraction(context.Context, string, string) (float64, error) {
	return 0, nil
}

func (*revocationStorage) FindOutpointsByMerkleState(context.Context, string, engine.MerkleState, uint32) ([]*transaction.Outpoint, error) {
	return nil, nil
}

func (*revocationStorage) ReconcileMerkleRoot(context.Context, string, uint32, *chainhash.Hash) error {
	return nil
}

func (*revocationStorage) LoadAncillaryBeef(context.Context, *engine.Output) error { return nil }

// hostRecorder acts as both a local SLAP tracker and the receiving SHIP host.
// It replaces the default HTTP transport, so the test makes no network calls.
// Its /submit count records transactions the engine sends to other hosts.
type hostRecorder struct {
	trackerURL  string
	receiverURL string
	mu          sync.Mutex
	submissions int
}

func newHostRecorder(t *testing.T) *hostRecorder {
	t.Helper()

	recorder := &hostRecorder{
		trackerURL:  "http://tracker.invalid",
		receiverURL: "http://receiver.invalid",
	}
	previous := http.DefaultTransport
	http.DefaultTransport = recorder
	t.Cleanup(func() { http.DefaultTransport = previous })
	return recorder
}

func (r *hostRecorder) Submissions() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.submissions
}

func (r *hostRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/submit" && req.URL.String() == r.receiverURL+"/submit" {
		r.mu.Lock()
		r.submissions++
		r.mu.Unlock()
		return jsonResponse(overlay.Steak{
			revocationTopic: &overlay.AdmittanceInstructions{OutputsToAdmit: []uint32{0}},
		})
	}
	if req.URL.Path != "/lookup" {
		return nil, errUnexpectedRequest
	}
	return r.lookupResponse(req)
}

func (r *hostRecorder) lookupResponse(req *http.Request) (*http.Response, error) {
	var question lookup.LookupQuestion
	if err := json.NewDecoder(req.Body).Decode(&question); err != nil {
		return nil, err
	}

	protocol, service, err := r.advertisedService(req, question.Service)
	if err != nil {
		return nil, err
	}
	beef, err := advertisementBEEF(req.Context(), protocol, r.receiverURL, service)
	if err != nil {
		return nil, err
	}
	return jsonResponse(lookup.LookupAnswer{
		Type:    lookup.AnswerTypeOutputList,
		Outputs: []*lookup.OutputListItem{{Beef: beef}},
	})
}

func (r *hostRecorder) advertisedService(req *http.Request, service string) (overlay.Protocol, string, error) {
	switch {
	case req.URL.String() == r.trackerURL+"/lookup" && service == "ls_slap":
		return overlay.ProtocolSLAP, "ls_ship", nil
	case req.URL.String() == r.receiverURL+"/lookup" && service == "ls_ship":
		return overlay.ProtocolSHIP, revocationTopic, nil
	default:
		return "", "", errUnexpectedLookup
	}
}

func jsonResponse(value any) (*http.Response, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}, nil
}

func advertisementBEEF(ctx context.Context, protocol overlay.Protocol, domain, service string) ([]byte, error) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		return nil, err
	}
	testWallet, err := wallet.NewCompletedProtoWallet(key)
	if err != nil {
		return nil, err
	}
	lockingScript, err := admintoken.NewOverlayAdminToken(testWallet, "repro").Lock(ctx, protocol, domain, service)
	if err != nil {
		return nil, err
	}
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: lockingScript})
	return tx.BEEF()
}
