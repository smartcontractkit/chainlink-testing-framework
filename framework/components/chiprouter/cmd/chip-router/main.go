package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	cepb "github.com/cloudevents/sdk-go/binding/format/protobuf/v2/pb"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	chippb "github.com/smartcontractkit/chainlink-common/pkg/chipingress/pb"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// logger is the router's logger. It mirrors framework.L's setup (CTF_LOG_LEVEL
// env var, console writer to stderr) so output is unchanged now that the
// binary no longer imports the framework module — the image build must stay
// self-contained (see the Dockerfile: the monorepo-local `replace` cannot
// resolve in its module-dir context).
var logger zerolog.Logger

func init() {
	lvlStr := os.Getenv("CTF_LOG_LEVEL")
	if lvlStr == "" {
		lvlStr = "info"
	}
	lvl, err := zerolog.ParseLevel(lvlStr)
	if err != nil {
		panic(err)
	}
	logger = log.Output(zerolog.ConsoleWriter{Out: os.Stderr}).Level(lvl)
}

const (
	defaultGRPCAddr  = "0.0.0.0:50051"
	defaultAdminAddr = "0.0.0.0:50050"
	forwardTimeout   = 10 * time.Second
	forwardParallel  = 8
)

type publishClient interface {
	Publish(context.Context, *cepb.CloudEvent, ...grpc.CallOption) (*chippb.PublishResponse, error)
	PublishBatch(context.Context, *chippb.CloudEventBatch, ...grpc.CallOption) (*chippb.PublishResponse, error)
	PublishBatchNoAck(context.Context, *chippb.CloudEventBatch, ...grpc.CallOption) (*chippb.PublishResponse, error)
}

// forwardedMetadataKeys are the incoming gRPC metadata keys copied to forwarded
// calls: the domain-routing header (beholder.DomainHeaderKey) and the NOP-info
// request. gRPC does not propagate incoming metadata to outgoing RPCs, so
// without this the router would silently strip them and subscribers could not
// tell which domain a batch belongs to.
var forwardedMetadataKeys = []string{"chainlink-domain", "x-include-nop-info"}

// forwardMetadata returns ctx with the forwardedMetadataKeys from its incoming
// metadata moved into outgoing metadata, for the router's subscriber calls.
func forwardMetadata(ctx context.Context) context.Context {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ctx
	}
	out := metadata.MD{}
	for _, key := range forwardedMetadataKeys {
		if vals := md.Get(key); len(vals) > 0 {
			out.Set(key, vals...)
		}
	}
	if len(out) == 0 {
		return ctx
	}
	return metadata.NewOutgoingContext(ctx, out)
}

type subscriber struct {
	id       string
	name     string
	endpoint string
	conn     *grpc.ClientConn
	client   publishClient
}

// label names a subscriber in error messages: its name (or id when unnamed)
// and, when known, its endpoint.
func (s *subscriber) label() string {
	name := s.name
	if name == "" {
		name = s.id
	}
	if s.endpoint == "" {
		return fmt.Sprintf("subscriber %q", name)
	}
	return fmt.Sprintf("subscriber %q (%s)", name, s.endpoint)
}

const (
	// noSubscribersMessage is the RPC error when nothing is registered.
	noSubscribersMessage = "no subscribers registered; register one with POST /subscribers " +
		`{"name": "...", "endpoint": "host:port"} on the router's admin address`

	// maxFailureDetails bounds how many subscribers or events an error message
	// spells out, and maxErrTextLen how much of one downstream RPC error it
	// quotes, so a large fan-out cannot produce an unbounded gRPC status.
	maxFailureDetails = 5
	maxErrTextLen     = 200
)

// forwardFailure records why one subscriber did not accept a forwarded request.
type forwardFailure struct {
	subscriber string
	reason     string
}

// describeFailures renders failures for an RPC error message: sorted by
// subscriber so the text does not depend on completion order, and bounded.
func describeFailures(failures []forwardFailure) string {
	sorted := append([]forwardFailure(nil), failures...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].subscriber < sorted[j].subscriber })
	parts := make([]string, 0, len(sorted))
	for i, f := range sorted {
		if i == maxFailureDetails {
			parts = append(parts, fmt.Sprintf("and %d more", len(sorted)-maxFailureDetails))
			break
		}
		parts = append(parts, f.subscriber+" "+f.reason)
	}
	return strings.Join(parts, "; ")
}

// rpcFailureReason words a failed forward, quoting at most maxErrTextLen of
// the downstream error.
func rpcFailureReason(method string, err error) string {
	text := err.Error()
	if len(text) > maxErrTextLen {
		text = text[:maxErrTextLen] + "..."
	}
	return fmt.Sprintf("%s RPC failed: %s", method, text)
}

// rejectionReason words a subscriber's per-event rejection, which may carry no
// reason text.
func rejectionReason(e *chippb.PublishError) string {
	if e.GetReason() == "" {
		return fmt.Sprintf("rejected (%s, no reason given)", e.GetErrorCode())
	}
	return e.GetReason()
}

// resultsMismatchReason words, for the caller, why a subscriber's response
// could not be used and how to fix the subscriber.
func resultsMismatchReason(got, events int) string {
	return fmt.Sprintf("returned %d results for %d events; a subscriber must return exactly one PublishResult per event, in input order (results[i] for events[i]), or no results to accept the whole batch", got, events)
}

type router struct {
	chippb.UnimplementedChipIngressServer

	mu          sync.RWMutex
	subscribers map[string]*subscriber
}

type registerSubscriberRequest struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
}

type registerSubscriberResponse struct {
	ID string `json:"id"`
}

type healthResponse struct {
}

func main() {
	if err := run(); err != nil {
		logger.Error().Msgf("chip router failed: %v", err)
		os.Exit(1)
	}
}

func run() error {
	grpcAddr := envOrDefault("CHIP_ROUTER_GRPC_ADDR", defaultGRPCAddr)
	adminAddr := envOrDefault("CHIP_ROUTER_ADMIN_ADDR", defaultAdminAddr)

	grpcLis, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return fmt.Errorf("listen grpc: %w", err)
	}
	defer grpcLis.Close()

	adminLis, err := net.Listen("tcp", adminAddr)
	if err != nil {
		return fmt.Errorf("listen admin: %w", err)
	}
	defer adminLis.Close()

	r := &router{subscribers: make(map[string]*subscriber)}

	grpcServer := grpc.NewServer()
	chippb.RegisterChipIngressServer(grpcServer, r)

	mux := http.NewServeMux()
	mux.HandleFunc("/health", r.handleHealth)
	mux.HandleFunc("/subscribers", r.handleSubscribers)
	mux.HandleFunc("/subscribers/", r.handleSubscriberByID)

	adminServer := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 2)
	go func() { errCh <- grpcServer.Serve(grpcLis) }()
	go func() { errCh <- adminServer.Serve(adminLis) }()

	logger.Info().Msgf("chip router started: grpc=%s admin=%s", grpcAddr, adminAddr)

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			grpcServer.GracefulStop()
		}()
		select {
		case <-done:
		case <-shutdownCtx.Done():
			grpcServer.Stop()
		}
		_ = adminServer.Shutdown(shutdownCtx)
		r.closeSubscribers()
		return nil
	case err := <-errCh:
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		logger.Error().Msgf("chip router server error: %v", err)
		return err
	}
}

// Ping matches the write-service's Ping: a static health response that never
// reaches the subscribers.
func (r *router) Ping(context.Context, *chippb.EmptyRequest) (*chippb.PingResponse, error) {
	return &chippb.PingResponse{Message: "pong"}, nil
}

// Publish matches the write-service's single-event contract (atlas
// chip-ingress internal/server): the RPC is all-or-nothing — it fails unless
// at least one subscriber accepted the event, and returns exactly one
// PublishResult on success.
func (r *router) Publish(ctx context.Context, event *cepb.CloudEvent) (*chippb.PublishResponse, error) {
	snapshot := r.snapshotSubscribers()
	if len(snapshot) == 0 {
		// Acking an event nothing carried would let a durable store delete it undelivered.
		return nil, status.Error(codes.Internal, noSubscribersMessage)
	}

	// accepted: some subscriber accepted the event (an accepted result or a
	// detail-less success) — sticky, so a later rejection cannot unset it.
	// rejection: recorded only while no subscriber has accepted. failures:
	// subscribers whose RPC failed, for the error message.
	var mu sync.Mutex
	accepted := false
	var rejection *chippb.PublishError
	var failures []forwardFailure

	var group errgroup.Group
	group.SetLimit(forwardParallel)
	for _, sub := range snapshot {
		group.Go(func() error {
			logger.Debug().Msgf("chip router forwarding event to subscriber id=%s name=%s endpoint=%s", sub.id, sub.name, sub.endpoint)
			forwardCtx, cancel := context.WithTimeout(forwardMetadata(ctx), forwardTimeout)
			defer cancel()
			resp, err := sub.client.Publish(forwardCtx, event)
			if err != nil {
				logger.Error().Msgf("chip router failed to forward event to subscriber id=%s name=%s endpoint=%s err=%v", sub.id, sub.name, sub.endpoint, err)
				mu.Lock()
				defer mu.Unlock()
				failures = append(failures, forwardFailure{subscriber: sub.label(), reason: rpcFailureReason("Publish", err)})
				return nil
			}
			logger.Debug().Msgf("chip router forwarded event to subscriber id=%s", sub.id)
			mu.Lock()
			defer mu.Unlock()
			if results := resp.GetResults(); len(results) > 0 && results[0].GetError() != nil {
				if !accepted && rejection == nil {
					rejection = results[0].GetError()
				}
				return nil
			}
			accepted = true
			return nil
		})
	}
	_ = group.Wait()

	if !accepted {
		if rejection != nil {
			return nil, status.Errorf(codes.Internal, "event rejected by subscribers: %s", rejectionReason(rejection))
		}
		return nil, status.Errorf(codes.Internal, "no subscriber accepted the event (%d registered): %s", len(snapshot), describeFailures(failures))
	}
	return &chippb.PublishResponse{Results: []*chippb.PublishResult{{EventId: event.GetId()}}}, nil
}

func (r *router) PublishBatch(ctx context.Context, batch *chippb.CloudEventBatch) (*chippb.PublishResponse, error) {
	return r.forwardBatch(ctx, batch, "PublishBatch", func(sub *subscriber, ctx context.Context, b *chippb.CloudEventBatch) (*chippb.PublishResponse, error) {
		return sub.client.PublishBatch(ctx, b)
	})
}

// PublishBatchNoAck mirrors PublishBatch's validation, partial-delivery and
// positional-results contract, but forwards with the no-ack RPC: a success
// means the batch was accepted for forwarding, not that a subscriber
// persisted it.
func (r *router) PublishBatchNoAck(ctx context.Context, batch *chippb.CloudEventBatch) (*chippb.PublishResponse, error) {
	return r.forwardBatch(ctx, batch, "PublishBatchNoAck", func(sub *subscriber, ctx context.Context, b *chippb.CloudEventBatch) (*chippb.PublishResponse, error) {
		return sub.client.PublishBatchNoAck(ctx, b)
	})
}

// forwardBatch fans a batch out to every subscriber via forward (PublishBatch
// or PublishBatchNoAck on the subscriber's client) and merges the responses
// into the write-service's per-event contract. method names the RPC in errors.
func (r *router) forwardBatch(ctx context.Context, batch *chippb.CloudEventBatch, method string, forward func(sub *subscriber, ctx context.Context, b *chippb.CloudEventBatch) (*chippb.PublishResponse, error)) (*chippb.PublishResponse, error) {
	// Matches the write-service: an empty batch is a no-op success and never
	// reaches the subscribers.
	if len(batch.GetEvents()) == 0 {
		return &chippb.PublishResponse{Results: []*chippb.PublishResult{}}, nil
	}

	snapshot := r.snapshotSubscribers()
	if len(snapshot) == 0 {
		// Acking events nothing carried would let a durable store delete them undelivered.
		return nil, status.Error(codes.Internal, noSubscribersMessage)
	}

	// anyForwarded: at least one subscriber's usable response arrived.
	// anyBatchAccepted: a subscriber accepted the whole batch without per-event
	// detail. detail: merged per-event results, index-aligned with the batch —
	// an acceptance always wins over a rejection, and a rejection only fills an
	// empty slot, so the outcome does not depend on subscriber completion order.
	// failures: why each unusable subscriber was ignored, for the error message.
	var mu sync.Mutex
	anyForwarded := false
	anyBatchAccepted := false
	detail := make([]*chippb.PublishResult, len(batch.GetEvents()))
	var failures []forwardFailure

	var group errgroup.Group
	group.SetLimit(forwardParallel)
	for _, sub := range snapshot {
		group.Go(func() error {
			logger.Debug().Msgf("chip router forwarding batch to subscriber id=%s name=%s endpoint=%s", sub.id, sub.name, sub.endpoint)
			forwardCtx, cancel := context.WithTimeout(forwardMetadata(ctx), forwardTimeout)
			defer cancel()
			resp, err := forward(sub, forwardCtx, batch)
			if err != nil {
				logger.Error().Msgf("chip router failed to forward batch to subscriber id=%s name=%s endpoint=%s err=%v", sub.id, sub.name, sub.endpoint, err)
				mu.Lock()
				defer mu.Unlock()
				failures = append(failures, forwardFailure{subscriber: sub.label(), reason: rpcFailureReason(method, err)})
				return nil
			}
			results := resp.GetResults()
			if len(results) > 0 && len(results) != len(batch.GetEvents()) {
				// The write-service returns one result per event in input order, so
				// a short or long list cannot be aligned with the batch. Treat it
				// as a failed forward rather than guess which events it covers, and
				// say so to the caller: this is a subscriber bug it can fix.
				reason := resultsMismatchReason(len(results), len(batch.GetEvents()))
				logger.Warn().Msgf("chip router ignoring batch response from subscriber id=%s name=%s endpoint=%s: %s", sub.id, sub.name, sub.endpoint, reason)
				mu.Lock()
				defer mu.Unlock()
				failures = append(failures, forwardFailure{subscriber: sub.label(), reason: reason})
				return nil
			}
			logger.Debug().Msgf("chip router forwarded batch to subscriber id=%s", sub.id)
			mu.Lock()
			defer mu.Unlock()
			anyForwarded = true
			if len(results) == 0 {
				// A detail-less success accepts the whole batch.
				anyBatchAccepted = true
				return nil
			}
			for i, res := range results {
				if res.GetError() == nil {
					detail[i] = res
				} else if detail[i] == nil {
					detail[i] = res
				}
			}
			return nil
		})
	}
	_ = group.Wait()

	// No subscriber accepted the batch: fail the RPC so every caller mode
	// retains and retries.
	if !anyForwarded {
		return nil, status.Errorf(codes.Internal, "no subscriber accepted the batch (%d registered): %s", len(snapshot), describeFailures(failures))
	}

	var rejected []string
	results := make([]*chippb.PublishResult, 0, len(batch.GetEvents()))
	for i, ev := range batch.GetEvents() {
		result := &chippb.PublishResult{EventId: ev.GetId()}
		if !anyBatchAccepted && detail[i] != nil && detail[i].GetError() != nil {
			result.Error = detail[i].GetError()
			rejected = append(rejected, fmt.Sprintf("event[%d] id=%q: %s", i, ev.GetId(), rejectionReason(result.Error)))
		}
		results = append(results, result)
	}

	// Transactional callers resolve the whole batch from the RPC outcome
	// alone, so any unaccepted event must fail the RPC (all-or-nothing).
	if batch.GetOptions().GetTransactionEnabled() && len(rejected) > 0 {
		shown := rejected
		if len(shown) > maxFailureDetails {
			shown = append(append([]string(nil), shown[:maxFailureDetails]...), fmt.Sprintf("and %d more", len(rejected)-maxFailureDetails))
		}
		return nil, status.Errorf(codes.Internal,
			"transaction_enabled=true and %d of %d events were rejected by subscribers (%s); fix the rejected events, or send the batch without transaction_enabled to deliver the accepted ones",
			len(rejected), len(batch.GetEvents()), strings.Join(shown, "; "))
	}
	return &chippb.PublishResponse{Results: results}, nil
}

func (r *router) handleHealth(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(healthResponse{})
}

func (r *router) handleSubscribers(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body registerSubscriberRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(w, fmt.Sprintf("decode request: %v", err), http.StatusBadRequest)
		return
	}
	body.Endpoint = strings.TrimSpace(body.Endpoint)
	if body.Endpoint == "" {
		http.Error(w, "endpoint is required", http.StatusBadRequest)
		return
	}
	body.Name = strings.TrimSpace(body.Name)

	r.mu.Lock()
	if existing := r.findSubscriberLocked(body.Name, body.Endpoint); existing != nil {
		r.mu.Unlock()
		logger.Info().Msgf("chip router reused subscriber id=%s name=%s endpoint=%s", existing.id, existing.name, existing.endpoint)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(registerSubscriberResponse{ID: existing.id})
		return
	}

	logger.Info().Msgf("chip router attempting to register subscriber name=%s endpoint=%s", body.Name, body.Endpoint)
	conn, err := grpc.NewClient(body.Endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		r.mu.Unlock()
		http.Error(w, fmt.Sprintf("dial subscriber: %v", err), http.StatusBadRequest)
		return
	}
	id := uuid.NewString()
	r.subscribers[id] = &subscriber{
		id:       id,
		name:     body.Name,
		endpoint: body.Endpoint,
		conn:     conn,
		client:   chippb.NewChipIngressClient(conn),
	}
	r.mu.Unlock()
	logger.Info().Msgf("chip router registered subscriber id=%s name=%s endpoint=%s", id, body.Name, body.Endpoint)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(registerSubscriberResponse{ID: id})
}

func (r *router) findSubscriberLocked(name, endpoint string) *subscriber {
	for _, sub := range r.subscribers {
		if sub.name == name && sub.endpoint == endpoint {
			return sub
		}
	}
	return nil
}

func (r *router) handleSubscriberByID(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimPrefix(req.URL.Path, "/subscribers/")
	if id == "" {
		http.Error(w, "subscriber id is required", http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	sub, ok := r.subscribers[id]
	if ok {
		delete(r.subscribers, id)
	}
	r.mu.Unlock()
	if ok && sub.conn != nil {
		_ = sub.conn.Close()
		logger.Info().Msgf("chip router unregistered subscriber id=%s name=%s endpoint=%s", id, sub.name, sub.endpoint)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (r *router) snapshotSubscribers() []*subscriber {
	r.mu.RLock()
	defer r.mu.RUnlock()
	snapshot := make([]*subscriber, 0, len(r.subscribers))
	for _, sub := range r.subscribers {
		snapshot = append(snapshot, sub)
	}
	return snapshot
}

func (r *router) closeSubscribers() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, sub := range r.subscribers {
		if sub.conn != nil {
			_ = sub.conn.Close()
		}
		delete(r.subscribers, id)
	}
}

func envOrDefault(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
