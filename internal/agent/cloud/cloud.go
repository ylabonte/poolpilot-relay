// Package cloud is the agent's thin HTTP client for the control-plane:
// enrollment-code redeem, controller registration, and alert delivery with a
// persistent outbox so alerts survive uplink outages and reboots.
package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ylabonte/poolpilot-relay/internal/agent/state"
	"github.com/ylabonte/poolpilot-relay/internal/useragent"
	"github.com/ylabonte/poolpilot-relay/wire"
)

// Typed errors the LAN API maps onto HTTP responses.
var (
	// ErrUnavailable: transport failure or 5xx — retry later (502 to the app).
	ErrUnavailable = errors.New("cloud unavailable")
	// ErrRejected: the cloud understood and said no (4xx) — do not retry.
	ErrRejected = errors.New("cloud rejected the request")
	// ErrQuotaExceeded: the cloud refused a controller registration because the
	// entitlement's controller quota is full (HTTP 409). Surfaced distinctly so
	// the LAN API can answer 409 quota_exceeded rather than a generic 502.
	// Deliberately not 429: that status belongs to the per-IP throttle, which is
	// transient, and the two are indistinguishable on status alone.
	ErrQuotaExceeded = errors.New("cloud controller quota exceeded")
	// ErrSubscriptionInactive: the cloud refused because the entitlement is not
	// active (HTTP 403 from relayFromBearer — the only source of 403 on the
	// /controllers routes (POST, GET, PUT, rotate) this sentinel is minted for;
	// other relay-authed routes DO have their own 403s, e.g. /device-vouchers'
	// "invite belongs to another household", so do not extend this mapping to
	// them without checking). It is also minted for devices/revoke-push, where
	// the only 403 is an admin-revoked household (relayFromBearerAnyTier).
	// Distinct from the generic ErrRejected for the same
	// reason ErrQuotaExceeded is: collapsing it loses the one fact the caller
	// needs. A lapsed subscription is a routine business event in a
	// subscription-gated product, it leaves cloud and agent perfectly
	// consistent, and it resolves itself on renewal — so a handler must not
	// report it as terminal or send the user down a destructive repair path.
	ErrSubscriptionInactive = errors.New("cloud entitlement inactive")
	// ErrVoucherCapReached: the cloud refused to broker an app-bearer voucher
	// because this relay already holds the maximum number of LIVE ones (HTTP 409
	// from /device-vouchers). Distinct from the generic ErrRejected for the same
	// reason ErrQuotaExceeded is, and here the lost fact is the valuable one: the
	// cap is checked BEFORE the invite is consumed, so the code is still good.
	// Folding it into "rejected" tells the user their invite is dead in the one
	// case the ceremony went out of its way to keep it alive, sending them off to
	// mint a replacement (or to re-run show-recovery) for nothing. Transient —
	// live vouchers expire in minutes — so retrying the SAME code is the advice.
	ErrVoucherCapReached = errors.New("cloud live-voucher cap reached")
	// ErrHouseholdDeviceCap: the cloud refused to broker an app-bearer voucher
	// because the HOUSEHOLD already holds its maximum of live app bearers
	// (HTTP 409 {"error":"too many active bearers"} from /device-vouchers,
	// poolpilot-cloud#278). Like ErrVoucherCapReached it is checked before the
	// invite is consumed, so the code is still good — but unlike it, it does
	// not clear by itself: a device has to be removed from the household (or
	// sign out) first. Folding it into ErrVoucherCapReached would tell the user
	// to wait a few minutes for a condition waiting never fixes.
	ErrHouseholdDeviceCap = errors.New("cloud household device cap reached")
	// ErrUnknownToken: POST /relay/status answered 401 — the control plane
	// knows neither this relay's token nor a tombstone for it. Distinct from
	// ErrUnavailable because the lifecycle watcher counts these (and only
	// these) toward parking the tunnel; it never discards credentials on it.
	ErrUnknownToken = errors.New("cloud does not recognise the relay token")
	// ErrNotSupported: the control plane does not have the route at all (404,
	// or 405 where Go's ServeMux knows the path under another method) — an
	// older cloud. Distinct from ErrRejected because it is not a verdict on
	// this relay: the same call succeeds once the cloud is upgraded, so a
	// periodic caller just tries again later.
	ErrNotSupported = errors.New("cloud does not support this route yet")
)

// maxResponseBytes caps how much of a control-plane response body is decoded.
const maxResponseBytes = 1 << 20

// RequestTimeout bounds every control-plane call; the relay must never hang a
// LAN-API request on a wedged uplink.
const RequestTimeout = 15 * time.Second

// Client talks to the control-plane. The bearer token and outbox live in the
// state store so delivery state survives restarts.
type Client struct {
	// syncMu makes SyncControllers single-flight and syncRerun is the request a
	// caller leaves when it finds the lock taken — see SyncControllers' doc.
	syncMu    sync.Mutex
	syncRerun atomic.Bool
	// removalMu / removalRerun make ReportDeviceRemovals single-flight the same
	// way syncMu / syncRerun do for SyncControllers.
	removalMu    sync.Mutex
	removalRerun atomic.Bool
	store        *state.Store
	http         *http.Client
	// now is the clock Drain judges alert staleness against. Defaults to
	// time.Now; tests in this package (same package, not _test) override it
	// directly rather than threading a parameter through every call site.
	now func() time.Time
	// alertsPausedUntil is when Drain may send again after a 429
	// (alertThrottlePause). Like told, in memory only and unguarded: the poller
	// goroutine is the only one that drains.
	alertsPausedUntil time.Time
	// told is the last alert per rule the cloud accepted since this start.
	told map[alertSource]toldAlert
}

// New builds a client around the shared state store.
func New(st *state.Store) *Client {
	return &Client{store: st, http: &http.Client{Timeout: RequestTimeout}, now: time.Now, told: map[alertSource]toldAlert{}}
}

// RedeemResult is the parsed POST /enroll/redeem response.
type RedeemResult struct {
	FrpcToken string     `json:"frpc_token"`
	FRPS      state.FRPS `json:"frps"`
}

// Redeem exchanges a one-time enrollment code for the per-relay credentials.
// The caller persists the result (this keeps redeem side-effect free on error).
//
// agent_id (issue poolpilot-cloud#32B) is this relay's own identity; the cloud rejects the
// redeem 403 when the code was bound (at mint) to a DIFFERENT agent_id. This is
// DEFENSE IN DEPTH, NOT a boundary against an attacker who has the code:
// agent_id is public (mDNS TXT `id`, unauthenticated GET /v1/info) and merely
// self-asserted here, so anyone who can obtain the code can read and replay the
// same agent_id. What it does buy: it cleanly rejects an honest wrong-relay
// mis-redeem WITHOUT burning the code (leave-live, so the right relay can still
// use it), and it blocks a code that leaked via a channel NOT carrying the
// agent_id to an off-LAN party. The actual defense against code interception /
// a rogue relay is Piece A (the app verifies the relay's out-of-band
// fingerprint + pins the LAN-API TLS, so the code only ever reaches the
// verified relay) — see docs/pairing-trust.md.
//
// deviceID is the relay-local id of the founding phone's device record, minted
// by the caller before this call and persisted only on success. The cloud links
// it to the app bearer that minted the code, so a later RevokePushForDevice for
// that id can remove the household entry behind it (wire.EnrollRedeemRequest).
func (c *Client) Redeem(ctx context.Context, baseURL, code, deviceID string) (RedeemResult, error) {
	var out RedeemResult
	body := wire.EnrollRedeemRequest{Code: code, AgentID: c.store.Get().AgentID, DeviceID: deviceID}
	status, err := c.doJSON(ctx, http.MethodPost, baseURL+"/enroll/redeem", "", body, &out)
	if err != nil {
		return RedeemResult{}, err
	}
	switch {
	case status == http.StatusOK:
		return out, nil
	case status == http.StatusTooManyRequests:
		// Only the per-IP throttle produces this here, and the code is still
		// unspent -- see RotateController for the same reasoning.
		return RedeemResult{}, fmt.Errorf("%w: redeem HTTP 429", ErrUnavailable)
	case status >= 400 && status < 500:
		return RedeemResult{}, fmt.Errorf("%w: redeem HTTP %d", ErrRejected, status)
	default:
		return RedeemResult{}, fmt.Errorf("%w: redeem HTTP %d", ErrUnavailable, status)
	}
}

// RegisterController registers the configured controller and returns its
// cloud identity. Bearer = the stored frpc token.
func (c *Client) RegisterController(ctx context.Context, cfg wire.ControllerConfig) (wire.ControllerConfigResponse, error) {
	s := c.store.Get()
	if !s.Enrolled() {
		return wire.ControllerConfigResponse{}, fmt.Errorf("%w: not enrolled", ErrRejected)
	}
	body := map[string]string{"preset": cfg.Preset, "lan_address": cfg.LanAddress, "label": cfg.Label}
	var out wire.ControllerConfigResponse
	status, err := c.doJSON(ctx, http.MethodPost, s.Cloud.BaseURL+"/controllers", s.Cloud.FrpcToken, body, &out)
	if err != nil {
		return wire.ControllerConfigResponse{}, err
	}
	switch {
	case status == http.StatusOK:
		return out, nil
	case status == http.StatusTooManyRequests:
		// Only the per-IP throttle produces this here (quota is 409 below), and
		// it is transient -- see RotateController for the same reasoning.
		return wire.ControllerConfigResponse{}, fmt.Errorf("%w: controllers HTTP 429", ErrUnavailable)
	case status == http.StatusConflict:
		return wire.ControllerConfigResponse{}, fmt.Errorf("%w: controllers HTTP 409", ErrQuotaExceeded)
	case status == http.StatusForbidden:
		return wire.ControllerConfigResponse{}, fmt.Errorf("%w: controllers HTTP 403", ErrSubscriptionInactive)
	case status >= 400 && status < 500:
		return wire.ControllerConfigResponse{}, fmt.Errorf("%w: controllers HTTP %d", ErrRejected, status)
	default:
		return wire.ControllerConfigResponse{}, fmt.Errorf("%w: controllers HTTP %d", ErrUnavailable, status)
	}
}

// UpdateController pushes a configured controller's CURRENT preset,
// lan_address and label to the control plane's row for guid (relay-authed
// PUT /controllers/{guid}; issue poolpilot-cloud#99). The row is otherwise
// write-once — CreateController at registration, copied forward verbatim by a
// GUID rotation — so without this call a ProCon.IP↔VIOLET switch on the same
// address (a PUT /v1/controllers dedup HIT) never reached the cloud. The GUID
// and both remote URLs are unchanged by design: this is a config refresh, not
// a rotation. Bearer = the stored frpc token.
//
// Status mapping mirrors RegisterController's: 429 is the per-IP throttle and
// 5xx/transport are ErrUnavailable (retry later); 403 is
// ErrSubscriptionInactive (recoverable — the row can be refreshed once the
// household is entitled again); every other 4xx is ErrRejected, which covers
// both "the cloud does not know this guid as ours" (404) and a control plane
// older than the route (405 from Go's ServeMux: DELETE /controllers/{guid}
// registers the same path there, and the public mux has no method-less
// catch-all that would turn a PUT into a handler hit) — neither is worth
// retrying.
func (c *Client) UpdateController(ctx context.Context, guid string, cfg wire.ControllerConfig) error {
	s := c.store.Get()
	if !s.Enrolled() {
		return fmt.Errorf("%w: not enrolled", ErrRejected)
	}
	body := map[string]string{"preset": cfg.Preset, "lan_address": cfg.LanAddress, "label": cfg.Label}
	status, err := c.doJSON(ctx, http.MethodPut, s.Cloud.BaseURL+"/controllers/"+guid, s.Cloud.FrpcToken, body, nil)
	if err != nil {
		return err
	}
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusTooManyRequests:
		return fmt.Errorf("%w: PUT controllers HTTP 429", ErrUnavailable)
	case status == http.StatusForbidden:
		return fmt.Errorf("%w: PUT controllers HTTP 403", ErrSubscriptionInactive)
	case status >= 400 && status < 500:
		return fmt.Errorf("%w: PUT controllers HTTP %d", ErrRejected, status)
	default:
		return fmt.Errorf("%w: PUT controllers HTTP %d", ErrUnavailable, status)
	}
}

// maxSyncRounds bounds one SyncControllers pass. Legitimate extra rounds are
// bounded by mid-flight config changes (each re-flag costs one round), so the
// cap never bites in practice; it is belt-and-braces against any future path
// that counted progress without actually clearing a flag — the shape that
// once turned this loop into a request storm (review round 2 on #52).
const maxSyncRounds = 4

// SyncControllers pushes every controller whose CloudSyncPending flag is set
// (a config change the control plane could not be told about when it
// happened — see state.Controller.CloudSyncPending) and clears the flag once
// the cloud has answered. It is the only thing that ever clears that flag.
// Callers: the poller's tick (the retry path) and lanapi's kickCloudSync,
// right after a dedup HIT has answered the app — never the request path.
//
// Single-flight: a caller that finds a pass running does not wait and makes
// no request of its own; it records a rerun request and returns nil. The
// running pass honors that request with one more pass after it releases the
// lock, so the change that prompted the call is sent now rather than at the
// next tick — even when the running pass ends without progress (say, stuck
// on another controller's black-holed PUT) and would otherwise have exited
// without re-reading state. The check runs after Unlock so a request that
// lands between the pass's last round and the unlock cannot slip through;
// if a third caller took the lock in that gap, that caller serves it.
//
// Per controller the flag is cleared on success and on ErrRejected (nothing a
// retry could change), kept on ErrUnavailable / ErrSubscriptionInactive. The
// clear is guarded by ConfigRev, not by comparing the sent values: a
// PUT /v1/controllers landing while the request is in flight bumps the rev
// and re-flags, and value equality could not tell that from "unchanged" when
// the value was changed and changed back (A->B->A) inside one round trip. A
// guarded-out clear leaves the newer flag standing, and the pass sends it in
// its next round: rounds repeat while the cloud accepted at least one push
// AND its clear was persisted, and something is still pending; they stop as
// soon as a round made no progress (every remaining push failed transiently),
// at maxSyncRounds, or the moment a clear cannot be persisted — Store.Update
// rolls the in-memory flag back on a persist failure (a wiped store, a full
// or read-only card), so counting that as progress would re-PUT the same
// controller every round. Returns the pass's first transient error, or the
// persist error, so a caller can log it.
func (c *Client) SyncControllers(ctx context.Context) error {
	if !c.syncMu.TryLock() {
		c.syncRerun.Store(true)
		return nil
	}
	err := c.syncPass(ctx)
	c.syncMu.Unlock()
	if c.syncRerun.Swap(false) {
		return c.SyncControllers(ctx)
	}
	return err
}

// syncPass is one SyncControllers pass under syncMu — see that doc.
func (c *Client) syncPass(ctx context.Context) error {
	for round := 0; round < maxSyncRounds; round++ {
		s := c.store.Get()
		if s.TunnelParked() {
			// Parked (see Drain): the flags stay set and are sent on resume.
			return nil
		}
		var roundErr error
		pending, accepted := 0, 0
		for _, ctrl := range s.Controllers {
			if !ctrl.CloudSyncPending || ctrl.GUID == "" {
				continue
			}
			pending++
			rev := ctrl.ConfigRev
			sent := wire.ControllerConfig{Preset: ctrl.EffectivePreset(), LanAddress: ctrl.LanAddress, Label: ctrl.Label}
			err := c.UpdateController(ctx, ctrl.GUID, sent)
			if err != nil && !errors.Is(err, ErrRejected) {
				if roundErr == nil {
					roundErr = err
				}
				continue
			}
			if err != nil {
				slog.Warn("controller config sync rejected by the control plane; giving up", "guid", ctrl.GUID, "err", err)
			}
			if uerr := c.store.Update(func(st *state.State) {
				cur := st.ControllerByGUID(ctrl.GUID)
				if cur == nil || cur.ConfigRev != rev {
					return // changed again mid-flight: the newer flag stands, the next round sends it
				}
				cur.CloudSyncPending = false
			}); uerr != nil {
				return uerr // the clear cannot land (wiped / disk): another round would only resend
			}
			accepted++
		}
		if pending == 0 || accepted == 0 {
			return roundErr
		}
	}
	return nil
}

// RotateController rotates a controller's public GUID (issue poolpilot-cloud#27's manual
// "regenerate a leaked public link" trigger): the cloud revokes the OLD guid
// and mints a fresh one for the SAME controller (lan_address/preset/label
// copied) in a single control-plane transaction, returning the new identity
// exactly like RegisterController's response. Bearer = the stored frpc token.
// Unlike RegisterController this never quota-checks (rotation is revoke+create
// = net-zero at the cloud, so a relay sitting at CONTROLLER_QUOTA can still
// rotate), so no 429 can come from the HANDLER — but the per-IP throttle in
// front of the whole public mux can still produce one, and that is transient,
// so it maps to ErrUnavailable rather than the terminal arm. 403 is separated
// out too: it is
// the control plane's "subscription inactive", which is recoverable and leaves
// both sides consistent — nothing like the unrecoverable 404 (an oldGUID the
// cloud doesn't recognize as this relay's) that the remaining 4xx map to. The
// caller must be able to tell those apart; see the rotate handler.
//
// The caller (lanapi's rotate handler) must call this BEFORE
// touching local state: on error nothing local may change, since the cloud
// call is what actually revokes/mints — a local GUID swap without a
// corresponding cloud rotation would desync the two.
func (c *Client) RotateController(ctx context.Context, oldGUID string) (wire.ControllerConfigResponse, error) {
	s := c.store.Get()
	if !s.Enrolled() {
		return wire.ControllerConfigResponse{}, fmt.Errorf("%w: not enrolled", ErrRejected)
	}
	var out wire.ControllerConfigResponse
	status, err := c.doJSON(ctx, http.MethodPost, s.Cloud.BaseURL+"/controllers/"+oldGUID+"/rotate", s.Cloud.FrpcToken, nil, &out)
	if err != nil {
		return wire.ControllerConfigResponse{}, err
	}
	switch {
	case status == http.StatusOK:
		return out, nil
	case status == http.StatusTooManyRequests:
		// Transient by definition, and reachable in production: the per-IP
		// throttle middleware fronts the WHOLE public mux, so it answers this
		// route long before the handler does. Left in the generic 4xx arm it
		// became a terminal "rotate_rejected", and the app would tell a user to
		// repair a working controller with delete + re-add over a one-second
		// brake. ErrUnavailable is the honest reading: nothing changed, retry.
		return wire.ControllerConfigResponse{}, fmt.Errorf("%w: controllers rotate HTTP 429", ErrUnavailable)
	case status == http.StatusForbidden:
		return wire.ControllerConfigResponse{}, fmt.Errorf("%w: controllers rotate HTTP 403", ErrSubscriptionInactive)
	case status >= 400 && status < 500:
		return wire.ControllerConfigResponse{}, fmt.Errorf("%w: controllers rotate HTTP %d", ErrRejected, status)
	default:
		return wire.ControllerConfigResponse{}, fmt.Errorf("%w: controllers rotate HTTP %d", ErrUnavailable, status)
	}
}

// ListControllers reads this relay's own controllers from the control plane:
// relay-authed GET /controllers (poolpilot-relay#80), bearer = the stored frpc
// token, no body, answered in the POST /controllers/list shape
// (wire.ControllerListResponse). Its job is the E2E URL backfill — a
// controller registered before the cloud emitted remote_e2e_url /
// remote_api_e2e_url learns them here, since registration is the only other
// time the cloud hands URLs out (rotation aside).
//
// Status mapping: 404/405 → ErrNotSupported (a cloud older than the route);
// 403 → ErrSubscriptionInactive (relayFromBearer's entitlement verdict);
// 429, 5xx and transport → ErrUnavailable; any other 4xx → ErrRejected. The
// backfill treats every error alike — try again at the next tick — so the
// distinctions are for the log line.
func (c *Client) ListControllers(ctx context.Context) (wire.ControllerListResponse, error) {
	s := c.store.Get()
	if !s.Enrolled() {
		return wire.ControllerListResponse{}, fmt.Errorf("%w: not enrolled", ErrRejected)
	}
	var out wire.ControllerListResponse
	status, err := c.doJSON(ctx, http.MethodGet, s.Cloud.BaseURL+"/controllers", s.Cloud.FrpcToken, nil, &out)
	if err != nil {
		return wire.ControllerListResponse{}, err
	}
	switch {
	case status == http.StatusOK:
		return out, nil
	case status == http.StatusNotFound, status == http.StatusMethodNotAllowed:
		return wire.ControllerListResponse{}, fmt.Errorf("%w: GET controllers HTTP %d", ErrNotSupported, status)
	case status == http.StatusForbidden:
		return wire.ControllerListResponse{}, fmt.Errorf("%w: GET controllers HTTP 403", ErrSubscriptionInactive)
	case status == http.StatusTooManyRequests:
		return wire.ControllerListResponse{}, fmt.Errorf("%w: GET controllers HTTP 429", ErrUnavailable)
	case status >= 400 && status < 500:
		return wire.ControllerListResponse{}, fmt.Errorf("%w: GET controllers HTTP %d", ErrRejected, status)
	default:
		return wire.ControllerListResponse{}, fmt.Errorf("%w: GET controllers HTTP %d", ErrUnavailable, status)
	}
}

// RevokeController best-effort revokes a controller in the cloud when the agent
// deletes it (relay-authed DELETE /controllers/{guid}). Bearer = the stored frpc
// token. A 404 is treated as success (already gone — idempotent). The caller
// logs but does not fail the local delete if the cloud is unreachable.
func (c *Client) RevokeController(ctx context.Context, guid string) error {
	s := c.store.Get()
	if !s.Enrolled() {
		return fmt.Errorf("%w: not enrolled", ErrRejected)
	}
	status, err := c.doJSON(ctx, http.MethodDelete, s.Cloud.BaseURL+"/controllers/"+guid, s.Cloud.FrpcToken, nil, nil)
	if err != nil {
		return err
	}
	switch {
	case status >= 200 && status < 300, status == http.StatusNotFound:
		return nil
	case status >= 400 && status < 500:
		return fmt.Errorf("%w: DELETE controllers HTTP %d", ErrRejected, status)
	default:
		return fmt.Errorf("%w: DELETE controllers HTTP %d", ErrUnavailable, status)
	}
}

// RevokePushForDevice sends ONE device-removal report to the cloud (POST
// /devices/revoke-push): the cloud revokes the phone's push tokens and drops
// this relay's link to its household entry, removing the entry (membership,
// app bearer, shared Pro) once no link is left (wire.DevicePushRevokeRequest).
// Bearer = the stored frpc token, the SAME relay-authed credential
// RevokeController uses, so the cloud scopes the revoke to this relay's own
// household without the agent needing to prove anything further about the
// device_id itself. The endpoint is idempotent (a device_id with nothing left
// to revoke still 200s).
//
// It is the transport only. Removals are reported through the durable queue
// (state.PendingDeviceRemoval, ReportDeviceRemovals), which decides from the
// status this returns whether an entry is settled or retried; the returned
// error wraps the status (see removalStatus).
func (c *Client) RevokePushForDevice(ctx context.Context, deviceID string) error {
	s := c.store.Get()
	if !s.Enrolled() {
		return fmt.Errorf("%w: not enrolled", ErrRejected)
	}
	return c.revokePush(ctx, s.Cloud, deviceID)
}

// revokePush is RevokePushForDevice against explicit credentials: the removal
// queue sends each entry with the credentials of the snapshot it checked the
// entry's identity against, so a re-pair landing mid-request can never put an
// old relay's device id under the new relay's token.
func (c *Client) revokePush(ctx context.Context, creds state.Cloud, deviceID string) error {
	status, err := c.doJSON(ctx, http.MethodPost, creds.BaseURL+"/devices/revoke-push", creds.FrpcToken,
		map[string]string{"device_id": deviceID}, nil)
	if err != nil {
		return err
	}
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusForbidden:
		return fmt.Errorf("%w: devices/revoke-push HTTP 403", ErrSubscriptionInactive)
	case status == http.StatusUnauthorized, status == http.StatusRequestTimeout, status == http.StatusTooManyRequests:
		return fmt.Errorf("%w: devices/revoke-push HTTP %d", ErrUnavailable, status)
	case status >= 400 && status < 500:
		return fmt.Errorf("%w: devices/revoke-push HTTP %d", ErrRejected, status)
	default:
		return fmt.Errorf("%w: devices/revoke-push HTTP %d", ErrUnavailable, status)
	}
}

// Removal-report retry policy (ReportDeviceRemovals).
const (
	// RemovalMaxAge is how long an unconfirmed removal stays queued. After it
	// the entry is dropped with a warning: the cloud keeps the household
	// entry until an owner removes it by hand (the app's Paired devices list
	// shows such leftovers) — the same
	// outcome the pre-queue, fire-once report had on its first failure.
	RemovalMaxAge = 30 * 24 * time.Hour
	// removalBackoffBase / removalBackoffMax bound the backoff after a
	// transient failure (transport error, timeout, 5xx, 401, 408, 429):
	// base·2^(attempts-1), capped. The poller's tick is the clock, so the
	// effective delay is rounded up to the next tick.
	removalBackoffBase = time.Minute
	removalBackoffMax  = time.Hour
	// removalBackoffInactive is the delay after a 403 on the removal report.
	// The control plane accepts POST /devices/revoke-push from any tier
	// (relayFromBearerAnyTier), so a free or lapsed household is not refused;
	// the only 403 left is "subscription revoked" for a household an admin
	// revoked. That is not terminal (an admin can lift it), but retrying it
	// every minute would only repeat the refusal. Since the agent holds the
	// queue while it knows of a revoke (removalsHeld), this 403 only arrives
	// when the revoke has not reached the agent yet, or from a control plane
	// older than poolpilot-cloud#275. The name predates the cloud lifting the
	// Pro gate on this route.
	removalBackoffInactive = 6 * time.Hour
)

// removalPassTimeout bounds one whole ReportDeviceRemovals pass, on top of
// each request's own RequestTimeout, so a slow cloud cannot hold the poller's
// tick for queue-length × RequestTimeout. Entries the deadline cuts off stay
// queued for the next tick. A var so tests can shorten it.
var removalPassTimeout = time.Minute

// ReportDeviceRemovals sends every due entry of the durable removal queue
// (state.State.PendingDeviceRemovals) to the cloud and settles it by the
// answer. It is the poller tick's retry path; lanapi's deleteDevice uses
// ReportDeviceRemoval for its immediate attempt instead. Single-flight like
// SyncControllers: a caller that finds a pass running records a rerun and
// returns nil, and the running pass makes one more pass after it releases the
// lock, so an entry queued mid-pass is still sent now rather than at the next
// tick. Each pass is bounded in total by removalPassTimeout.
//
// Per entry:
//   - queued under another cloud identity than the current one
//     (state.PendingDeviceRemoval.CloudIdentity non-empty and different) →
//     dropped unsent, logged at ERROR with its device id. Its device id
//     belongs to a relay identity that no longer exists here; sending it with
//     the new token would be wrong, and the old token is gone. The cloud entry
//     behind it then remains and shows up as an extra row in the app's
//     paired-devices list for the owner to remove. An entry with an EMPTY
//     marker (queued before the field existed) counts as the current identity.
//   - 2xx → reported; removed. The route is idempotent, so a repeat after a
//     lost response is harmless.
//   - 4xx other than 401/403/408/429 → removed with a warning. The cloud
//     answers 400 only for a body it can never accept (bad JSON, missing or
//     over-long device_id), and 404/405 means a control plane without the
//     route — nothing a retry of the same request could change. An unknown
//     device_id is NOT one of these: the cloud 200s it.
//   - 403 ("subscription revoked": an admin-revoked household) → kept, next
//     attempt after removalBackoffInactive (see that constant).
//   - transport error, timeout, 5xx, 401, 408, 429 → kept, exponential
//     backoff. A 401 is the lifecycle machinery's business (it parks the
//     tunnel after repeated ones); the queue only waits.
//   - older than RemovalMaxAge → dropped unattempted, with a warning.
//
// Each entry is sent with the credentials of the same snapshot its identity
// was checked against, never re-read from the store mid-request.
//
// Nothing is sent while the agent is not enrolled, or while removalsHeld:
// parked as unknown, or suspended as admin-revoked — every report would be
// refused. A relay parked for a subscription reason (lapsed, free) still
// reports: the cloud accepts the route from any tier. Held entries are kept
// and go out once that changes (a re-pair flush is the exception). Returns
// the pass's first non-terminal error, or a persist error, so a caller can
// log it.
func (c *Client) ReportDeviceRemovals(ctx context.Context) error {
	if !c.removalMu.TryLock() {
		c.removalRerun.Store(true)
		return nil
	}
	passCtx, cancel := context.WithTimeout(ctx, removalPassTimeout)
	err := c.removalPass(passCtx, removalPassOpts{})
	cancel()
	c.removalMu.Unlock()
	if c.removalRerun.Swap(false) {
		return c.ReportDeviceRemovals(ctx)
	}
	return err
}

// ReportDeviceRemoval is deleteDevice's immediate attempt: it sends ONLY the
// queue entry for deviceID, by the same rules as ReportDeviceRemovals, and
// leaves every other entry to the poller. The caller bounds it with ctx's
// deadline. If a pass is already running it sends nothing and asks that pass
// for a rerun, which picks the new entry up; it never waits for the lock, so
// the request path cannot queue behind a slow pass.
func (c *Client) ReportDeviceRemoval(ctx context.Context, deviceID string) error {
	if !c.removalMu.TryLock() {
		c.removalRerun.Store(true)
		return nil
	}
	defer c.removalMu.Unlock()
	return c.removalPass(ctx, removalPassOpts{only: deviceID})
}

// FlushDeviceRemovals is the queue's last chance before the relay's cloud
// credentials are replaced (lanapi's pairFirst, after a successful redeem and
// BEFORE persisting the new token): it sends every queued entry once more
// under the credentials still in the store — the OLD identity's, which is
// the only one these entries may ever go out with — ignoring backoff and a
// parked tunnel, since there will be no later attempt. The caller bounds it
// with ctx's deadline and then discards whatever is left.
//
// It waits for a running pass to finish (polling, until ctx is done) rather
// than skipping, because a skipped flush is a lost report; a pass that is
// still running at the deadline makes the flush return ctx's error unsent.
// It can never send under the new token: the token is not in the store yet,
// and each entry goes out with the snapshot its identity was checked against.
func (c *Client) FlushDeviceRemovals(ctx context.Context) error {
	for !c.removalMu.TryLock() {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: device removal flush: %v", ErrUnavailable, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	defer c.removalMu.Unlock()
	return c.removalPass(ctx, removalPassOpts{flush: true})
}

// removalPassOpts selects what one removalPass covers.
type removalPassOpts struct {
	// only, when non-empty, limits the pass to that device id's entry.
	only string
	// flush sends every entry regardless of its backoff or removalsHeld
	// (FlushDeviceRemovals).
	flush bool
}

// removalsHeld reports whether removal reports must wait although the relay is
// enrolled. Removal is cleanup, and the cloud takes POST /devices/revoke-push
// from a household of any tier, refusing only an admin-revoked one (403). So
// of the parked states (state.State.TunnelParked) only two hold the queue:
// LifecycleUnknown (the cloud did not recognise the token, so a report could
// only bounce) and a suspension whose reason is RelayReasonRevoked. A
// suspension for lapsed, free or any other reason does not: it is the
// household that just lost Pro, and its removals must still reach the cloud.
// This is the only park-time exception among the Pro-gated calls: Drain and
// SyncControllers stay on TunnelParked.
func removalsHeld(s state.State) bool {
	switch s.Cloud.Lifecycle {
	case state.LifecycleUnknown:
		return true
	case state.LifecycleSuspended:
		return s.Cloud.LifecycleReason == wire.RelayReasonRevoked
	}
	return false
}

// removalPass is one pass under removalMu over the entries opts selects.
func (c *Client) removalPass(ctx context.Context, opts removalPassOpts) error {
	only := opts.only
	s := c.store.Get()
	if len(s.PendingDeviceRemovals) == 0 || !s.Enrolled() || (removalsHeld(s) && !opts.flush) {
		return nil
	}
	identity := s.CloudIdentity()
	var firstErr error
	for _, p := range s.PendingDeviceRemovals {
		if only != "" && p.DeviceID != only {
			continue
		}
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%w: device removal pass cut off: %v", ErrUnavailable, err)
			}
			return firstErr
		}
		// An empty marker predates the field and counts as the current
		// identity; only a non-empty, different one is stale.
		if p.CloudIdentity != "" && p.CloudIdentity != identity {
			slog.Error("discarding unreported device removal: queued under another cloud identity; its cloud entry remains for the owner to remove",
				"device_id", p.DeviceID, "queued_at", p.CreatedAt, "attempts", p.Attempts)
			if err := c.settleRemoval(p.DeviceID, nil); err != nil {
				return err
			}
			continue
		}
		now := c.now()
		if now.Sub(p.CreatedAt) > RemovalMaxAge {
			slog.Warn("dropping unreported device removal: too old", "device_id", p.DeviceID, "queued_at", p.CreatedAt, "attempts", p.Attempts)
			if err := c.settleRemoval(p.DeviceID, nil); err != nil {
				return err
			}
			continue
		}
		if now.Before(p.NextAttemptAt) && !opts.flush {
			continue
		}
		err := c.revokePush(ctx, s.Cloud, p.DeviceID)
		switch {
		case err == nil:
			if err := c.settleRemoval(p.DeviceID, nil); err != nil {
				return err
			}
		case errors.Is(err, ErrRejected):
			slog.Warn("dropping device removal the cloud refused", "device_id", p.DeviceID, "err", err)
			if err := c.settleRemoval(p.DeviceID, nil); err != nil {
				return err
			}
		default:
			delay := removalBackoff(p.Attempts + 1)
			if errors.Is(err, ErrSubscriptionInactive) {
				delay = removalBackoffInactive
			}
			next := c.now().Add(delay)
			if perr := c.settleRemoval(p.DeviceID, func(q *state.PendingDeviceRemoval) {
				q.Attempts++
				q.NextAttemptAt = next
			}); perr != nil {
				return perr
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("device removal report deferred (device_id=%s, next=%s): %w", p.DeviceID, next.Format(time.RFC3339), err)
			}
		}
	}
	return firstErr
}

// settleRemoval removes the queue entry for deviceID (retry == nil) or applies
// retry to it, against the CURRENT document — matched by device id, so an
// entry queued or capped away while the request was in flight is never
// clobbered by position.
func (c *Client) settleRemoval(deviceID string, retry func(*state.PendingDeviceRemoval)) error {
	if err := c.store.Update(func(st *state.State) {
		for i := range st.PendingDeviceRemovals {
			if st.PendingDeviceRemovals[i].DeviceID != deviceID {
				continue
			}
			if retry != nil {
				retry(&st.PendingDeviceRemovals[i])
			} else {
				st.PendingDeviceRemovals = append(st.PendingDeviceRemovals[:i], st.PendingDeviceRemovals[i+1:]...)
			}
			return
		}
	}); err != nil {
		return fmt.Errorf("cloud: settle device removal: %w", err)
	}
	return nil
}

// removalBackoff is the delay before attempt n+1 after n transient failures.
func removalBackoff(attempts int) time.Duration {
	d := removalBackoffBase
	for i := 1; i < attempts && d < removalBackoffMax; i++ {
		d *= 2
	}
	return min(d, removalBackoffMax)
}

// ReleaseReasonUnpaired is the reason the last-device unpair sends with
// POST /relay/release (poolpilot-relay#115): the relay's last paired device
// left over the LAN, and the relay resets exactly like a factory reset. A
// factory reset itself sends no reason; the control plane records a bodyless
// release as "factory_reset". A control plane that does not know the reason
// yet ignores the body and records the call as a factory reset too, so the
// slot is released either way.
const ReleaseReasonUnpaired = "unpaired"

// Release best-effort releases this relay's cloud-side quota slot on a
// factory reset (POST /relay/release, relay-bearer). reason "" sends no body
// (the factory reset); a non-empty reason is sent as {"reason":"..."} (the
// last-device unpair, ReleaseReasonUnpaired). Like RevokePushForDevice's body,
// it is a plain JSON object, not a wire type: the control plane documents the
// route and its reasons. Unlike RevokeController/RevokePushForDevice, baseURL
// and frpcToken are explicit arguments rather than read from c.store.Get():
// the caller (lanapi's resetLikeFactory) invokes this AFTER the state store
// was wiped, so the call must not depend on the store's post-wipe state.
// (Wipe removes the file and blocks further Update, but leaves the in-memory
// doc readable until the process exits — relying on that quirk would be
// fragile.) The caller takes both from the document as it was wiped
// (state.Store.WipeIf) and passes them in, the same way Redeem takes an
// explicit baseURL before the store is populated.
//
// A 404 means an old control plane without the route yet — best-effort, and
// version skew must never fail the reset — so it is treated as success, the
// same idempotent-404 reading RevokeController gives an already-gone
// controller.
func (c *Client) Release(ctx context.Context, baseURL, frpcToken, reason string) error {
	var body any
	if reason != "" {
		body = map[string]string{"reason": reason}
	}
	status, err := c.doJSON(ctx, http.MethodPost, baseURL+"/relay/release", frpcToken, body, nil)
	if err != nil {
		return err
	}
	switch {
	case status >= 200 && status < 300, status == http.StatusNotFound:
		return nil
	case status >= 400 && status < 500:
		return fmt.Errorf("%w: relay/release HTTP %d", ErrRejected, status)
	default:
		return fmt.Errorf("%w: relay/release HTTP %d", ErrUnavailable, status)
	}
}

// BrokerVoucher exchanges a household invite code for an app-bearer voucher
// (POST /device-vouchers, bearer = the stored per-relay frpc token). The agent
// calls it in the middle of the LAN pairing ceremony and hands the voucher
// straight back to the joining phone inside its pair response — it is not
// persisted, not logged, and never used by the agent itself.
//
// This is the JOIN half of the ceremony: the cloud consumes the invite (single
// use, TTL-bounded, and only if it belongs to THIS relay's household) and
// answers with a voucher carrying role "member". A 4xx means the code is
// rejected — expired, already used, or somebody else's — and must not be
// retried. The exceptions are the two 409s, which leave the code alive:
// ErrVoucherCapReached (retry the same code in minutes) and
// ErrHouseholdDeviceCap (retry the same code once a device is removed).
//
// Note what is NOT sent: no agent_id. The device-code ceremony this replaced
// bound its code to one relay as defence in depth against an honest mis-redeem
// (see Redeem's doc for that mechanism, which enrolment still uses), but here
// the cloud checks something strictly stronger and authenticated — the
// frpc_token proves which household is asking, and an invite from a different
// one is refused without being consumed.
//
// deviceID is the relay-local id the joining phone's device record will carry,
// minted by the caller before this call: the cloud records it on the voucher so
// the bearer it mints is linked to that device (wire.DeviceVoucherRequest).
//
// pairingProof is the phone's optional proof from its pair request
// (wire.PairRequest.PairingProof), forwarded unchanged and omitted from the
// body when empty. Like the voucher, it is not persisted, not logged and never
// put into an error: it is a credential of the phone's, and the relay only
// carries it (poolpilot-relay#117).
func (c *Client) BrokerVoucher(ctx context.Context, inviteCode, deviceID, pairingProof string) (wire.DeviceVoucherResponse, error) {
	return c.brokerVoucher(ctx, wire.DeviceVoucherRequest{InviteCode: inviteCode, DeviceID: deviceID, PairingProof: pairingProof}, "invite")
}

// BrokerRecoveryVoucher is the RECOVERY half: no invite, and the voucher comes
// back carrying role "owner".
//
// The only credential it presents is the relay's frpc_token. That is deliberate
// and it is the design (docs/app-bearer-contract.md §3): holding that token means read access
// to the relay's state file, i.e. root on the box, which docs/pairing-trust.md
// already declares the out-of-band trust root. The caller MUST have verified
// the operator's one-time recovery code first (internal/agent/recovery) — the
// cloud cannot check it, so this method is exactly as strong as the caller's
// discipline about calling it.
//
// deviceID links the minted owner bearer to the recovering phone's device
// record, and pairingProof is forwarded exactly as in BrokerVoucher.
func (c *Client) BrokerRecoveryVoucher(ctx context.Context, deviceID, pairingProof string) (wire.DeviceVoucherResponse, error) {
	return c.brokerVoucher(ctx, wire.DeviceVoucherRequest{Recovery: true, DeviceID: deviceID, PairingProof: pairingProof}, "recovery")
}

func (c *Client) brokerVoucher(ctx context.Context, body wire.DeviceVoucherRequest, what string) (wire.DeviceVoucherResponse, error) {
	s := c.store.Get()
	if !s.Enrolled() {
		return wire.DeviceVoucherResponse{}, fmt.Errorf("%w: not enrolled", ErrRejected)
	}
	var out wire.DeviceVoucherResponse
	status, errCode, err := c.doJSONErrCode(ctx, http.MethodPost, s.Cloud.BaseURL+"/device-vouchers", s.Cloud.FrpcToken, body, &out)
	if err != nil {
		return wire.DeviceVoucherResponse{}, err
	}
	switch {
	case status == http.StatusOK:
		return out, nil
	case status == http.StatusTooManyRequests:
		// The per-IP throttle in front of the whole public mux, not a decision
		// about this request — transient, so the caller may retry. Same reading
		// RotateController applies to the same status.
		return wire.DeviceVoucherResponse{}, fmt.Errorf("%w: device-vouchers (%s) HTTP 429", ErrUnavailable, what)
	case status == http.StatusForbidden:
		// Either the household is admin-revoked or the invite belongs to
		// somebody else. Both are terminal for this attempt and neither consumed
		// the code, so the generic rejected arm is the honest answer.
		return wire.DeviceVoucherResponse{}, fmt.Errorf("%w: device-vouchers (%s) HTTP 403", ErrRejected, what)
	case status == http.StatusConflict && errCode == cloudErrTooManyActiveBearers:
		// The household's device cap (poolpilot-cloud#278), refused ahead of
		// consuming the invite. The code survives, but retrying in a few minutes
		// will not help until a device is removed — hence its own error.
		return wire.DeviceVoucherResponse{}, fmt.Errorf("%w: device-vouchers (%s) HTTP 409", ErrHouseholdDeviceCap, what)
	case status == http.StatusConflict:
		// The live-voucher cap ("too many live vouchers"), refused ahead of
		// consuming the invite. The code survives, so this must not reach the
		// user as "your code is dead". Any other or unreadable 409 body lands
		// here too: it is how every relay up to v0.12.0 read a 409, and an
		// older cloud never sends the household-cap body above.
		return wire.DeviceVoucherResponse{}, fmt.Errorf("%w: device-vouchers (%s) HTTP 409", ErrVoucherCapReached, what)
	case status >= 400 && status < 500:
		return wire.DeviceVoucherResponse{}, fmt.Errorf("%w: device-vouchers (%s) HTTP %d", ErrRejected, what, status)
	default:
		return wire.DeviceVoucherResponse{}, fmt.Errorf("%w: device-vouchers (%s) HTTP %d", ErrUnavailable, what, status)
	}
}

// UpdateAdvisory means the running version has a known security issue, fixed
// in FixedIn. Informational only: it never triggers an install. A relay whose
// owner disabled auto-update is escalated to (the app nags), never overridden
// — design doc §2.5.
type UpdateAdvisory struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
	FixedIn  string `json:"fixed_in"`
}

// UpdateCheckResult is the control plane's answer to CheckUpdate. Target is
// empty when the relay is already on the highest promoted release.
//
// Note there is deliberately NO download URL here: the agent derives that from
// its own compile-time base, so a compromised control plane cannot point the
// fleet at an arbitrary host (design doc §8).
type UpdateCheckResult struct {
	Target       string          `json:"target"`
	Advisory     *UpdateAdvisory `json:"advisory"`
	RecheckAfter int             `json:"recheck_after"` // seconds
}

// CheckUpdate reports the running version to the control plane and returns the
// version this relay should be on. Subscription-independent by design: the
// endpoint accepts free and lapsed relays (see internal/api's
// relayFromBearerAnyTier), so this must never be gated on tunnel state.
//
// A 401 is ErrUnknownToken (the control plane does not know this relay's
// token); every other non-200 is ErrUnavailable. The updater uses the former
// to have the lifecycle watcher ask POST /relay/status once — the only cloud
// call a relay with no tunnel still makes (poolpilot-cloud#242).
func (c *Client) CheckUpdate(ctx context.Context, currentVersion string) (UpdateCheckResult, error) {
	s := c.store.Get()
	var out UpdateCheckResult
	body := map[string]string{"version": currentVersion}
	status, err := c.doJSON(ctx, http.MethodPost, s.Cloud.BaseURL+"/update-check", s.Cloud.FrpcToken, body, &out)
	if err != nil {
		return UpdateCheckResult{}, err
	}
	if status == http.StatusUnauthorized {
		return UpdateCheckResult{}, fmt.Errorf("%w: update-check: status 401", ErrUnknownToken)
	}
	if status != http.StatusOK {
		return UpdateCheckResult{}, fmt.Errorf("%w: update-check: status %d", ErrUnavailable, status)
	}
	return out, nil
}

// RelayStatus asks the control plane why this relay's tunnel cannot log in
// (POST /relay/status, relay-bearer, bodyless; poolpilot-cloud#242). It is the
// lifecycle watcher's only signal — frp has no server→client message.
//
// Returns the response only for a 200 whose State this agent recognises
// (wire.RelayState*). A 401 is ErrUnknownToken. Everything else — 404/405 from
// a control plane older than the route, the per-IP throttle's 429, 5xx,
// transport failures, an undecodable body, or a State added after this agent
// was built — is ErrUnavailable, i.e. "no signal": the caller changes nothing.
//
// baseURL and frpcToken are explicit (like Release), not read from the store:
// the caller must know exactly which credentials the answer is about, so it can
// refuse to apply it once they have changed (state.Store.UpdateIfToken).
func (c *Client) RelayStatus(ctx context.Context, baseURL, frpcToken string) (wire.RelayStatusResponse, error) {
	if frpcToken == "" {
		return wire.RelayStatusResponse{}, fmt.Errorf("%w: not enrolled", ErrRejected)
	}
	var out wire.RelayStatusResponse
	status, err := c.doJSON(ctx, http.MethodPost, baseURL+"/relay/status", frpcToken, nil, &out)
	if err != nil {
		return wire.RelayStatusResponse{}, err
	}
	switch {
	case status == http.StatusOK:
		switch out.State {
		case wire.RelayStateActive, wire.RelayStateSuspended, wire.RelayStateDeleted:
			// Reason is informational, but it is persisted (Cloud.LifecycleReason),
			// logged and echoed in /v1/status: keep only a documented value, so a
			// misbehaving control plane cannot plant arbitrary text there. The
			// allow-list also makes an undocumented reason fail open: it reads as
			// "", which removalsHeld does not hold, so removal reports still go out.
			out.Reason = knownRelayReason(out.Reason)
			return out, nil
		default:
			return wire.RelayStatusResponse{}, fmt.Errorf("%w: relay/status: unrecognised state %q", ErrUnavailable, out.State)
		}
	case status == http.StatusUnauthorized:
		return wire.RelayStatusResponse{}, fmt.Errorf("%w: relay/status HTTP 401", ErrUnknownToken)
	default:
		return wire.RelayStatusResponse{}, fmt.Errorf("%w: relay/status HTTP %d", ErrUnavailable, status)
	}
}

// knownRelayReason returns reason when it is one of the documented
// wire.RelayReason* values, else "".
func knownRelayReason(reason string) string {
	switch reason {
	case wire.RelayReasonLapsed, wire.RelayReasonFree, wire.RelayReasonRevoked, wire.RelayReasonHouseholdDeleted, wire.RelayReasonRelayDeleted:
		return reason
	default:
		return ""
	}
}

// SendAlert queues the alert into the persistent outbox FIRST, then attempts
// to drain the queue (see Drain). A transport failure keeps the queue for
// the next poll tick; queueing failure is the only hard error.
func (c *Client) SendAlert(ctx context.Context, req wire.AlertRequest) error {
	if err := c.store.Update(func(s *state.State) {
		s.Outbox = append(s.Outbox, req)
	}); err != nil {
		return fmt.Errorf("cloud: queue alert: %w", err)
	}
	if err := c.Drain(ctx); err != nil {
		// Delivery is best-effort here — the alert is safely queued.
		slog.Warn("alert delivery deferred", "err", err)
	}
	return nil
}

// alertStaleness bounds how old a queued alert may be, judged by the wire's
// OccurredAt (agent-stamped at enqueue time, RFC 3339), before Drain drops it
// unattempted instead of delivering it. It exists for issue poolpilot-cloud#90: while a
// household is lapsed, the cloud answers 401/403 at postAlert and Drain
// deliberately KEEPS the queue for that status (see this function's doc) —
// that is the right call for a short cloud-side auth hiccup, but a billing
// lapse can run for weeks, filling the queue to state.OutboxLimit. The moment
// the subscription renews, the very next drain would otherwise flush the
// whole backlog as one burst of days- or weeks-old water-chemistry pushes.
//
// Dropping instead of delivering is safe FOR wire.TransitionEnter and
// wire.TransitionRenotify: alert.stepBanded's renotifyIfDue re-fires a
// renotify at the rule's CooldownSeconds for as long as the underlying
// condition persists, so a genuinely still-relevant alert comes back on its
// own once the queue is draining again. The one configuration where that
// safety net does NOT apply is CooldownSeconds <= 0 (renotifyIfDue returns
// false forever), but that is not reachable in practice: alert.ValidateRules
// has rejected CooldownSeconds <= 0 on every path that writes rules (PUT
// .../alert-rules, internal/agent/lanapi) since the alert engine's very
// first commit, and alert.SeedDefaults always seeds a positive
// default (6h / 24h). So every rule capable of queueing an Enter/Renotify
// also re-notifies while its condition persists.
//
// wire.TransitionRecover does NOT have that safety net, so it never goes
// stale. A recovery commits with rs.Notified = false (stepBanded), so
// renotifyIfDue — which bails immediately unless rs.Notified is true — can
// never reconstruct a dropped one: it is a one-shot correction to an
// already-delivered Enter/Renotify, not a re-derivable fact. Silently dropping
// it would leave the user's most recent push permanently claiming an active
// problem that has, in fact, cleared. This cannot bring the burst back: a value
// flapping at a band edge during a weeks-long lapse queues one Enter/Recover
// pair per episode, but supersededAlert leaves at most one Recover per rule.
//
// 1 hour, an explicit, accepted trade-off, NOT a bound past which nothing is
// noticeable: it is short compared to a billing lapse (weeks), so a
// reactivation burst collapses to nothing, and any outage under the bound
// drains within minutes of reconnecting with zero effect (the ordinary
// uplink-blip case state.OutboxLimit's "lost internet for a month" doc
// comment targets). Past the bound, though, a still-persisting Enter IS
// silenced until the next renotify tick — up to CooldownSeconds later (~5h
// worst case at the 6h band default, ~23h for the 24h stale watchdog) — in
// exchange for never flushing a backlog of hours-to-weeks-old pushes at
// once. That is the maintainer's accepted shape of the trade for both the
// billing-lapse case and a genuine multi-hour+ outage; it is not a claim
// that outages longer than an hour go unaffected.
//
// alert_event on the cloud is not a substitute for keeping these: it is
// written only on successful delivery (internal/api/alerts.go), so during
// the lapse itself nothing is recorded there either, and it has no
// user-facing read surface (dedupe + rate-limit checks + admin UI only) —
// which is what makes preserving stale entries here worthless as well as
// noisy.
const alertStaleness = time.Hour

// alertThrottlePause is how long Drain sends nothing after a 429 that did not
// settle the alert. A fixed pause instead of the Retry-After header: the
// control plane's per-IP throttle refills within seconds, its hourly alert
// budget sends no such header, and a poll (down to 3 s) or a burst of SendAlert
// calls would otherwise repeat the refused request each time.
const alertThrottlePause = 30 * time.Second

// alertDuplicateWindow is how long, counted from arrival, the control plane
// answers an identical alert with cloudErrDuplicateAlert.
const alertDuplicateWindow = 5 * time.Minute

// alertSource names one rule of one controller. The controller belongs to it:
// the default rule ids are the same on every controller.
type alertSource struct{ controllerGUID, ruleID string }

func sourceOf(a wire.AlertRequest) alertSource {
	return alertSource{a.ControllerGUID, a.RuleID}
}

// toldAlert is the last alert of a rule the cloud accepted, and when.
type toldAlert struct {
	alert wire.AlertRequest
	at    time.Time
	// held is the rule's alert the cloud called a duplicate although alert says
	// something else (zero: none). It waits until at+alertDuplicateWindow.
	// Normally the cloud means one it got BEFORE alert, so the person has not
	// heard held; with unsure, the cloud may mean held itself.
	held wire.AlertRequest
	// unsure: since alert, a request of this rule got no answer, so the person
	// may have heard more than alert. Then the whole rule waits while an alert
	// is held, and nothing is dropped as already over.
	unsure bool
}

// sameNews reports whether a and b leave the person with the same last word:
// both all-clears, or both alarms of one severity.
func sameNews(a, b wire.AlertRequest) bool {
	aOver, bOver := a.Transition == wire.TransitionRecover, b.Transition == wire.TransitionRecover
	return aOver == bOver && (aOver || a.Severity == b.Severity)
}

// supersededAlert reports whether an entry queued later (rest) replaces a: a
// later Enter/Renotify of the same rule replaces everything before it, a later
// Recover only another Recover. So at most the latest Enter/Renotify and the
// Recover after it remain: a finished episode is still told as alarm and
// all-clear, and an all-clear never follows or replaces a newer alarm.
func supersededAlert(a wire.AlertRequest, rest []wire.AlertRequest) bool {
	for _, r := range rest {
		if sourceOf(r) == sourceOf(a) && (r.Transition != wire.TransitionRecover || a.Transition == wire.TransitionRecover) {
			return true
		}
	}
	return false
}

// staleAlert reports whether a is an Enter/Renotify older than alertStaleness
// as of now; a Recover never is (see alertStaleness). A missing or unparseable
// OccurredAt is treated as NOT stale (fail open): OccurredAt is documented
// "informational" and has always been optional on the wire, so an entry
// queued by an older build, or a hand-built request that never set it, must
// keep its pre-existing deliver-don't-drop behaviour rather than being
// silently discarded by a check it predates.
func staleAlert(a wire.AlertRequest, now time.Time) bool {
	if a.Transition == wire.TransitionRecover || a.OccurredAt == "" {
		return false
	}
	occurred, err := time.Parse(time.RFC3339, a.OccurredAt)
	if err != nil {
		return false
	}
	return now.Sub(occurred) > alertStaleness
}

// heldAndOver reports whether q[i] is an alarm the cloud held back whose
// all-clear is queued behind it, or that all-clear when an all-clear is already
// the last the person heard. Neither is news any more.
func (c *Client) heldAndOver(q []wire.AlertRequest, i int) bool {
	a, last := q[i], c.told[sourceOf(q[i])]
	if last.unsure {
		return false
	}
	if a.Transition == wire.TransitionRecover {
		return last.alert.Transition == wire.TransitionRecover && slices.Contains(q[:i], last.held)
	}
	return a == last.held && slices.ContainsFunc(q[i+1:], func(r wire.AlertRequest) bool {
		return sourceOf(r) == sourceOf(a) && r.Transition == wire.TransitionRecover
	})
}

// trimOutbox drops the queued alerts not worth sending any more and returns
// what is left.
func (c *Client) trimOutbox() ([]wire.AlertRequest, error) {
	now := c.now()
	drop := func(q []wire.AlertRequest, i int) bool {
		return supersededAlert(q[i], q[i+1:]) || staleAlert(q[i], now) || c.heldAndOver(q, i)
	}
	q := c.store.Get().Outbox
	dropped := false
	for i := range q {
		if drop(q, i) {
			dropped = true
			slog.Warn("dropping outdated queued alert", "guid", q[i].ControllerGUID, "rule", q[i].RuleID, "transition", q[i].Transition, "occurred_at", q[i].OccurredAt)
		}
	}
	if !dropped {
		return q, nil
	}
	var kept []wire.AlertRequest
	if err := c.store.Update(func(st *state.State) {
		for i := range st.Outbox {
			if !drop(st.Outbox, i) {
				kept = append(kept, st.Outbox[i])
			}
		}
		st.Outbox = slices.Clone(kept)
	}); err != nil {
		return nil, fmt.Errorf("cloud: trim outbox: %w", err)
	}
	return kept, nil
}

// nextAlert picks the alert to send: the oldest of the rule that was told
// least recently (never told first, then queue order). A rule that keeps
// flapping thus cannot use up the hourly alert budget ahead of the others.
// A rule whose next alert is held is skipped; ok is false when nothing is left to send.
func (c *Client) nextAlert(q []wire.AlertRequest) (next wire.AlertRequest, ok bool) {
	seen := map[alertSource]bool{}
	var nextAt time.Time
	for _, a := range q {
		src := sourceOf(a)
		if seen[src] {
			continue
		}
		seen[src] = true
		last := c.told[src]
		if last.held != (wire.AlertRequest{}) && (last.unsure || a == last.held) && c.now().Before(last.at.Add(alertDuplicateWindow)) {
			continue
		}
		if !ok || last.at.Before(nextAt) {
			next, nextAt, ok = a, last.at, true
		}
	}
	return next, ok
}

// Drain delivers the queued alerts that still matter: it drops the superseded
// and the stale ones (supersededAlert, staleAlert), then sends the rest, in
// order within a rule and the least recently told rule first (nextAlert). Per
// answer:
//   - 2xx → delivered, remove.
//   - 429 with the body cloudErrDuplicateAlert → the cloud recorded an
//     identical alert within alertDuplicateWindow. Normally that is this alert
//     or the same news, so remove. But when the rule's last accepted alert says
//     something else (alarm, all-clear, alarm again), the person would be left
//     with that: keep it and send it again once the window has passed. Other
//     rules go on meanwhile. A worse alarm does not wait, and an alarm that
//     is over by then is dropped (heldAndOver), unless a request of the rule
//     got no answer (toldAlert.unsure). After a restart the last alert is
//     unknown, and a duplicate counts as delivered. One gap is left: if the
//     response to an all-clear is lost and the alarm returns within the window
//     and before the all-clear is retried, the relay takes the duplicate for
//     the alarm it told, and the person is left with the all-clear until the
//     next reminder.
//   - any other 429 → keep the queue, send nothing for alertThrottlePause and
//     return ErrUnavailable: the per-IP throttle and the hourly alert budget
//     both refuse BEFORE the alert is recorded or pushed, and an unknown or
//     missing body is no proof that it was.
//   - 401/403 → treated like 5xx (keep the queue): a cloud-side auth hiccup — a
//     token store restored from backup, a deploy race — is not reliably
//     permanent, and draining through it would destroy every queued alert one
//     by one.
//   - remaining 4xx → validation-rejected, drop + log.
//   - transport error or 5xx → keep the queue and return ErrUnavailable.
//
// While the tunnel is parked (state.State.TunnelParked — the control plane
// said the household is not entitled, or does not know the token) Drain sends
// nothing and keeps the queue: every delivery would be refused, once per poll
// tick. The rules above still trim it once delivery resumes.
func (c *Client) Drain(ctx context.Context) error {
	for {
		s := c.store.Get()
		if len(s.Outbox) == 0 || s.TunnelParked() {
			return nil
		}
		if c.now().Before(c.alertsPausedUntil) {
			return fmt.Errorf("%w: alerts delivery paused after HTTP 429 (queued=%d)", ErrUnavailable, len(s.Outbox))
		}
		queued, err := c.trimOutbox()
		if err != nil {
			return err
		}
		next, ok := c.nextAlert(queued)
		if !ok {
			return nil
		}

		var resp wire.AlertResponse
		status, errCode, err := c.doJSONErrCode(ctx, http.MethodPost, s.Cloud.BaseURL+"/alerts", s.Cloud.FrpcToken, next, &resp)
		if err != nil || status >= 500 || status == http.StatusUnauthorized || status == http.StatusForbidden {
			if last, known := c.told[sourceOf(next)]; known && (err != nil || status >= 500) {
				last.unsure = true
				c.told[sourceOf(next)] = last
			}
			return fmt.Errorf("%w: alerts delivery (queued=%d, status=%d)", ErrUnavailable, len(queued), status)
		}
		duplicate := status == http.StatusTooManyRequests && errCode == cloudErrDuplicateAlert
		src, now := sourceOf(next), c.now()
		switch {
		case duplicate:
			last, known := c.told[src]
			if known && !sameNews(last.alert, next) && now.Before(last.at.Add(alertDuplicateWindow)) {
				last.held = next
				c.told[src] = last
				slog.Info("alert kept: the cloud still counts it as a duplicate of an earlier episode", "rule", next.RuleID, "transition", next.Transition)
				continue
			}
			c.told[src] = toldAlert{alert: next, at: now}
		case status == http.StatusTooManyRequests:
			c.alertsPausedUntil = now.Add(alertThrottlePause)
			return fmt.Errorf("%w: alerts delivery throttled (queued=%d, status=429, error=%q)", ErrUnavailable, len(queued), errCode)
		case status >= 400:
			slog.Warn("dropping undeliverable alert", "status", status, "rule", next.RuleID, "transition", next.Transition)
		default:
			c.told[src] = toldAlert{alert: next, at: now}
		}
		if err := c.removeQueuedAlert(next); err != nil {
			return err
		}
	}
}

// removeQueuedAlert removes the first queued entry equal to a. By value, not
// position: the outbox may have been cleared while the request was in flight.
func (c *Client) removeQueuedAlert(a wire.AlertRequest) error {
	if err := c.store.Update(func(st *state.State) {
		if i := slices.Index(st.Outbox, a); i >= 0 {
			st.Outbox = slices.Delete(slices.Clone(st.Outbox), i, i+1)
		}
	}); err != nil {
		return fmt.Errorf("cloud: remove queued alert: %w", err)
	}
	return nil
}

// cloudErrTooManyActiveBearers is the control plane's error literal for the
// household's live-app-bearer cap (poolpilot-cloud internal/api: add-device,
// redeem-voucher and, since poolpilot-cloud#278, /device-vouchers).
const cloudErrTooManyActiveBearers = "too many active bearers"

// cloudErrDuplicateAlert is the control plane's error literal for the one 429
// on POST /alerts that means "already recorded" (see wire.AlertRequest).
const cloudErrDuplicateAlert = "duplicate alert"

// maxErrorBodyBytes caps how much of a control-plane ERROR body is read: an
// error body is a one-field {"error": "..."} object, so anything bigger is not
// one and is not worth a Pi's memory.
const maxErrorBodyBytes = 4 << 10

// doJSON is doJSONErrCode without the error code, for the callers that read
// the status alone.
func (c *Client) doJSON(ctx context.Context, method, url, bearer string, in, out any) (int, error) {
	status, _, err := c.doJSONErrCode(ctx, method, url, bearer, in, out)
	return status, err
}

// doJSONErrCode sends a request (method) with an optional JSON body (nil in →
// no body) and decodes a JSON response (when out != nil and the body parses).
// Returns the HTTP status; transport failures map to ErrUnavailable.
//
// It also returns the control plane's error code: the "error" field of a
// non-2xx {"error": "..."} body, or "" when the body is absent, oversized or
// not that shape. Best effort by design — a caller must treat "" as "no more
// than the status says", never as a verdict of its own.
func (c *Client) doJSONErrCode(ctx context.Context, method, url, bearer string, in, out any) (int, string, error) {
	var bodyReader io.Reader
	if in != nil {
		payload, err := json.Marshal(in)
		if err != nil {
			return 0, "", fmt.Errorf("cloud: encode request: %w", err)
		}
		bodyReader = bytes.NewReader(payload)
	}
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return 0, "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	useragent.Set(req.Header)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode < 300 {
		// Bounded: every control-plane response is small, and an unbounded
		// decode would let a misbehaving server exhaust a Pi's memory.
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(out); err != nil {
			return resp.StatusCode, "", fmt.Errorf("%w: decode response: %v", ErrUnavailable, err)
		}
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, maxErrorBodyBytes)).Decode(&e) == nil {
			return resp.StatusCode, e.Error, nil
		}
	}
	return resp.StatusCode, "", nil
}
