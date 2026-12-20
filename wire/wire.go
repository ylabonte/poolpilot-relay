// Package wire holds the JSON contract types shared between the cloud
// control-plane, the relay agent, and (later) the PoolPilot apps. These shapes are
// the API contract the app-side integration builds against — changing a field
// here is a breaking wire change, treat it like one.
//
// Durations ride the wire as integer seconds (not Go duration strings) so the
// Kotlin/Swift clients never parse "6h0m0s".
package wire

import "github.com/ylabonte/poolpilot-relay/bands"

// APISubdomainSuffix marks a controller's LAN-API label. On its own it builds
// the retired host "<guid>-api.<subdomain host>", still carried in
// remote_api_url but no longer served; it is also the base of
// APIE2ESubdomainSuffix below. Controller GUIDs are 32-char hex (idgen.GUID),
// so a "-api" label can never collide with a real GUID.
const APISubdomainSuffix = "-api"

// E2ESubdomainSuffix and APIE2ESubdomainSuffix build the end-to-end encrypted
// remote vhosts (poolpilot-relay#80): "<guid>-e2e.<subdomain host>" for the
// controller plane and "<guid>-api-e2e.<subdomain host>" for the tunneled LAN
// API. On these names TLS is terminated by the relay itself, with its pinned
// LAN certificate; the cloud routes them by SNI (frps vhostHTTPSPort) and
// never decrypts. Like "-api", neither suffix can collide with a 32-hex GUID,
// and "<guid>-api-e2e" stays a single DNS label (40 chars).
//
// The relay never builds an E2E URL from these: the control plane is
// authoritative for the URLs (remote_e2e_url / remote_api_e2e_url below), and
// the relay registers whatever label those URLs carry. The constants document
// the label grammar both sides use.
const (
	E2ESubdomainSuffix    = "-e2e"
	APIE2ESubdomainSuffix = APISubdomainSuffix + E2ESubdomainSuffix
)

// E2ECtrlProxyPrefix and E2EAPIProxyPrefix name a controller's two frp https
// proxies: "e2e-<GUID>" (controller plane) and "e2eapi-<GUID>" (LAN API) — the
// only proxies a current relay registers. The cloud's frps plugin checks
// ownership by subdomain and accepts exactly these names for the two E2E
// labels. They differ from the "ctrl-<GUID>" / "api-<GUID>" http proxies that
// relays up to v0.12.x register; the cloud refuses those (poolpilot-cloud#297).
const (
	E2ECtrlProxyPrefix = "e2e-"
	E2EAPIProxyPrefix  = "e2eapi-"
)

// RelayTokenMetaKey is the frp connection-metadata key that carries the
// per-relay credential (metadatas.token on the wire): internal/agent/tunnel
// sets it when it builds the frpc's ClientCommonConfig, internal/frpplugin
// reads it back on Login/NewProxy/Ping/CloseProxy to authenticate the relay.
const RelayTokenMetaKey = "token"

// ---- Agent LAN API (HTTPS :8443, self-signed cert pinned via mDNS TXT fp) ----

// InfoResponse is GET /v1/info — the unauthenticated discovery probe.
type InfoResponse struct {
	AgentID       string   `json:"agent_id"`
	Version       string   `json:"version"`
	Paired        bool     `json:"paired"`
	Enrolled      bool     `json:"enrolled"`
	Fingerprint   string   `json:"fingerprint"` // "sha256/<base64 SPKI hash>"
	PresetSupport []string `json:"preset_support"`
	// PollIntervalSeconds is the relay's EFFECTIVE controller poll cadence
	// (poolpilot-relay#68). Its presence is also the capability signal: a relay
	// that serves GET/PUT /v1/poll-interval always reports it (> 0), an older
	// relay omits it — so clients gate the poll-interval control on it being
	// non-zero. Non-secret (a cadence grants nothing), hence fine on this
	// unauthenticated probe.
	PollIntervalSeconds int `json:"poll_interval_seconds,omitempty"`
}

// PairRequest is POST /v1/pair (D2), the one LAN-only ceremony. Exactly one of
// the three codes is set, and which one selects the flow:
//
//   - EnrollmentCode — FIRST pairing of an un-paired relay. Redeeming it at the
//     cloud enrols the relay and pairs the phone that already owns the household
//     (it minted the code with its own owner bearer), so no voucher is involved.
//   - InviteCode — a second phone JOINING that household. The relay exchanges it
//     at the cloud for a member voucher and returns it below. This is the only
//     place an invite code is ever redeemable: the cloud has no route that lets a
//     phone redeem one directly, which is what makes household membership
//     require physical presence at the pool.
//   - RecoveryCode — the physical-access ceremony. Verified by the AGENT itself
//     against `poolpilot-relay show-recovery`'s derivation (no cloud round trip
//     for this step), after which the relay brokers an OWNER voucher.
//
// Either way the ceremony mints a fresh per-device LAN bearer, and it stays
// LAN-only on both listeners — the tunnel mux answers 403 lan_only.
type PairRequest struct {
	EnrollmentCode string `json:"enrollment_code,omitempty"`
	// InviteCode is a household invite minted by an owner (POST /invites).
	InviteCode string `json:"invite_code,omitempty"`
	// RecoveryCode is the one-time code printed by `poolpilot-relay
	// show-recovery` on the relay's console.
	RecoveryCode string `json:"recovery_code,omitempty"`
	DeviceName   string `json:"device_name,omitempty"`
	// PairingProof is the optional, opaque proof the phone fetched from the
	// cloud's POST /app-bearer/pairing-proof (PairingProofResponse) with the
	// household entry it will present on the voucher redeem
	// (poolpilot-relay#117, poolpilot-cloud#305). It tells the cloud that the
	// phone already holds an entry in the household, so a household at its
	// device cap can still admit it: the pairing reuses that entry and takes
	// no extra slot.
	//
	// The relay only carries it: on an invite join or an owner recovery it is
	// forwarded unchanged as DeviceVoucherRequest.PairingProof, and on a first
	// pairing (EnrollmentCode) it is ignored, since no voucher is brokered.
	// It is credential-like, so the relay never interprets, logs or stores it,
	// and never refuses a pairing because of it — the cloud ignores any proof
	// it does not accept. Absent from an older app; omitted when empty.
	//
	// One proof per pair attempt. An install with entries in several
	// households cannot know the relay's household in advance, so on a 409
	// household_device_quota it fetches the proof of its next entry and
	// retries with the SAME code: that refusal persists nothing on the relay
	// and consumes nothing at the cloud, so the code stays good.
	PairingProof string `json:"pairing_proof,omitempty"`
}

// PairResponse returns the pairing bearer token — shown once, never again
// (the agent stores only its hash). DeviceID is this phone's stable handle in
// the device list; the app keeps it to recognize its own entry (the "current"
// device) and to self-revoke.
type PairResponse struct {
	PairingToken string `json:"pairing_token"`
	AgentID      string `json:"agent_id"`
	DeviceID     string `json:"device_id"`
	// AppBearerVoucher is the cloud credential the join and recovery flows
	// broker on the phone's behalf: it trades it at POST
	// /app-bearer/redeem-voucher for its own app bearer in this relay's
	// household. Absent on a first pairing, where the phone already holds one.
	//
	// It is single-use and expires in minutes, so the app must redeem it as the
	// next step of the same flow rather than storing it. VoucherRole ("member" |
	// "owner") is what the redeem will mint — advisory, for the UI; the server
	// reads the role off its own stored row and never from a client.
	AppBearerVoucher string `json:"app_bearer_voucher,omitempty"`
	VoucherRole      string `json:"voucher_role,omitempty"`
	VoucherExpiresAt string `json:"voucher_expires_at,omitempty"` // RFC 3339
}

// DeviceInfo is one paired phone in GET /v1/devices. The token hash is NEVER
// exposed — only the opaque device id, its label, when it paired, and whether it
// is the device that made THIS request.
type DeviceInfo struct {
	DeviceID  string `json:"device_id"`
	Label     string `json:"label,omitempty"`
	CreatedAt string `json:"created_at,omitempty"` // RFC 3339
	Current   bool   `json:"current"`
}

// DevicesResponse is the GET /v1/devices body: the agent's active (non-revoked)
// devices, newest last. It serializes as a bare JSON array.
type DevicesResponse []DeviceInfo

// ControllerConfig is the PUT /v1/controllers body (pairing-token authed). The
// agent live-probes the controller before accepting and registers with the
// cloud on first configure.
type ControllerConfig struct {
	Preset     string `json:"preset"` // one of preset.Supported(): "procon-ip", "violet"
	LanAddress string `json:"lan_address"`
	Username   string `json:"username,omitempty"`
	Password   string `json:"password,omitempty"`
	UseHTTPS   bool   `json:"use_https,omitempty"`
	Label      string `json:"label,omitempty"`
}

// ControllerConfigResponse carries the cloud-assigned identity.
//
// RemoteURL and RemoteAPIURL name the cloud-terminated hosts of relays up to
// v0.12.x. Nothing serves them any more: the cloud refuses those proxies
// (poolpilot-cloud#297). Current relays serve only the E2E pair below, but
// still pass both through wherever this package carries them, until the control
// plane stops delivering them: app 1.2 requires the remote_url key here,
// skips a controller with an empty remote_url when it joins a household
// (GET /v1/controllers), and matches controllers on remote_api_url.
type ControllerConfigResponse struct {
	GUID      string `json:"guid"`
	RemoteURL string `json:"remote_url"`
	// RemoteAPIURL is the relay's own LAN API at the cloud-terminated
	// "<guid>-api.<host>", which relays up to v0.12.x served with the same
	// pairing bearer (all /v1/* except /v1/pair, which stays LAN-only). Empty
	// from pre-R5 control-planes — the agent then derives it locally from the
	// GUID + subdomain host.
	RemoteAPIURL string `json:"remote_api_url,omitempty"`
	// RemoteE2EURL and RemoteAPIE2EURL are the end-to-end encrypted twins of
	// RemoteURL and RemoteAPIURL (poolpilot-relay#80): TLS on them terminates
	// at the relay with the pinned LAN certificate. Set only by a control
	// plane that has the E2E plane enabled — empty means "not available yet",
	// and a client must then not fall back to anything; the relay never
	// derives them locally.
	RemoteE2EURL    string `json:"remote_e2e_url,omitempty"`
	RemoteAPIE2EURL string `json:"remote_api_e2e_url,omitempty"`
}

// ControllerInfo is one configured controller in GET /v1/controllers. It NEVER
// carries the controller credentials (username/password) — those live only in
// the relay's state.json and never leave it.
type ControllerInfo struct {
	GUID         string `json:"guid"`
	Label        string `json:"label,omitempty"`
	LanAddress   string `json:"lan_address"`
	RemoteURL    string `json:"remote_url,omitempty"`
	RemoteAPIURL string `json:"remote_api_url,omitempty"`
	// RemoteE2EURL / RemoteAPIE2EURL — see ControllerConfigResponse.
	RemoteE2EURL    string `json:"remote_e2e_url,omitempty"`
	RemoteAPIE2EURL string `json:"remote_api_e2e_url,omitempty"`
	// Preset is the controller type the agent DRIVES this controller as — one
	// of preset.Supported() ("procon-ip" | "violet"), the same vocabulary the
	// app submitted in ControllerConfig.Preset (issue poolpilot-cloud#100). It
	// lets a client verify its own per-profile controller type against what the
	// relay actually talks to instead of probing or guessing. Additive and
	// omitempty: an agent older than this field sends nothing, and a client
	// must treat "" as "unknown", never as a mismatch.
	Preset string `json:"preset,omitempty"`
}

// ControllersResponse is the GET /v1/controllers body: the agent's configured
// controllers. It serializes as a bare JSON array.
type ControllersResponse []ControllerInfo

// ControllerListRequest is POST /controllers/list on the CONTROL PLANE (not
// the agent) — the app-authed read behind GUID-rotation repair, issue poolpilot-cloud#27.
//
// The bearer alone identifies the caller. The body exists only to carry the
// attestation challenge: that guard verifies an iOS assertion over the exact
// request bytes, which is why this read is a POST at all.
//
// It carried an app_user_id until the identity rework; the field is gone rather
// than deprecated because — unlike its siblings below — no entry in the
// cross-repo parity fixture pins this shape, so the relay could drop it without
// waiting for the app repo.
type ControllerListRequest struct {
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
}

// CloudControllerInfo is one entry in ControllerListResponse. Its guid, label,
// lan_address, remote_url, remote_api_url and preset fields carry the SAME
// JSON names as ControllerInfo (the agent's own GET /v1/controllers) so an app
// can feed both into a single matcher; relay_id is the one addition, naming
// the owning relay so a multi-relay entitlement's controllers can be grouped.
// relay_id is the control plane's opaque row id — never a capability, and
// never a substitute for the bearer that authorizes the read. Like
// ControllerInfo it NEVER carries controller credentials.
type CloudControllerInfo struct {
	GUID         string `json:"guid"`
	Label        string `json:"label,omitempty"`
	LanAddress   string `json:"lan_address"`
	RemoteURL    string `json:"remote_url,omitempty"`
	RemoteAPIURL string `json:"remote_api_url,omitempty"`
	RelayID      string `json:"relay_id,omitempty"`
	// RemoteE2EURL / RemoteAPIE2EURL — see ControllerConfigResponse. Same JSON
	// names as ControllerInfo's, for the same single-matcher reason.
	RemoteE2EURL    string `json:"remote_e2e_url,omitempty"`
	RemoteAPIE2EURL string `json:"remote_api_e2e_url,omitempty"`
	// Preset mirrors ControllerInfo.Preset from the control plane's own
	// controller row. That row is kept current by the agent's relay-authed
	// PUT /controllers/{guid} (issue poolpilot-cloud#99), so an app resolving
	// its controller on the away leg learns the same type it would on the LAN.
	// Empty from a control plane older than that field — same "unknown, not a
	// mismatch" rule as ControllerInfo.Preset.
	Preset string `json:"preset,omitempty"`
}

// ControllerListResponse is the POST /controllers/list body. An object rather
// than a bare array (unlike ControllersResponse) so the response can grow
// fields without breaking clients.
//
// The relay also reads this shape from the relay-authed GET /controllers (the
// relay's own controllers, bearer = its frpc token), to backfill the E2E URLs
// of controllers registered before the control plane emitted them.
type ControllerListResponse struct {
	Controllers []CloudControllerInfo `json:"controllers"`
}

// WebSessionResponse is POST /v1/controllers/{guid}/web-session: the app calls
// it (pairing-bearer authed, on either leg) immediately before opening the
// controller's native web UI in its in-app browser, and loads the session URL
// as the WebView's first navigation. That URL redeems a single-use token for
// the session cookie the ctrl vhost requires on every request (issue
// poolpilot-cloud#27) and redirects to the controller's root.
//
// The relay builds the whole URL — the client must not assemble it. ExpiresIn
// is how many seconds the embedded token stays redeemable, NOT the lifetime of
// the resulting session.
//
// SessionE2EURL is that bootstrap on the controller's end-to-end encrypted
// host (RemoteE2EURL + "/__session?t=<token>"). SessionURL is the same
// bootstrap on the cloud-terminated RemoteURL host. Relays up to v0.12.x
// always fill SessionURL, and fill SessionE2EURL too when the controller has
// an E2E host (v0.11.0 on); they answer 409 remote_access_not_configured for a
// controller without a RemoteURL. Current relays serve no RemoteURL host: they
// leave SessionURL empty, and answer that 409 for a controller without an E2E
// host. The token binds the controller, not a hostname, so it redeems on
// either host — but only once.
type WebSessionResponse struct {
	// SessionURL must never become omitempty: app 1.2 decodes it as a
	// required field (RelayWebSessionResponse.sessionUrl has no default), so
	// a response without the key fails to decode — the relay sends "".
	SessionURL    string `json:"session_url"`
	SessionE2EURL string `json:"session_e2e_url,omitempty"`
	ExpiresIn     int    `json:"expires_in"`
}

// StatusResponse is GET /v1/status.
type StatusResponse struct {
	Paired bool         `json:"paired"`
	Tunnel TunnelStatus `json:"tunnel"`
	// Controller is the index-0 controller, kept during the multi-controller
	// transition so pre-multi apps keep working; new clients read Controllers.
	Controller ControllerStatus `json:"controller"`
	// Controllers is the per-controller status (one entry per configured
	// controller). Additive — apps that ignore it are unaffected.
	Controllers []ControllerStatus `json:"controllers,omitempty"`
	Alerts      AlertsStatus       `json:"alerts"`
}

type TunnelStatus struct {
	State     string `json:"state"` // "disabled" | "connecting" | "connected" | "error"
	LastError string `json:"last_error,omitempty"`
	// APIState mirrors State for the second (LAN-API) proxy; "" when the tunnel
	// is disabled. Additive — apps that ignore it are unaffected.
	APIState string `json:"api_state,omitempty"`
	// E2EState / E2EAPIState are the end-to-end plane's proxies
	// (poolpilot-relay#80) — same vocabulary as State, worst-of for the
	// headline — and E2ELastError the E2E ctrl proxy's error. While no frp
	// service runs (not built yet, or failed) they mirror the service-level
	// state and error. All absent only while no controller has E2E proxies.
	// Additive.
	//
	// Relays up to v0.12.x report State/APIState for their cloud-terminated
	// http proxies only. Current relays have no such proxies:
	// State/LastError/APIState carry the same values as the E2E fields whenever
	// any are present, and otherwise the service-level state ("disabled" while
	// a service runs with no E2E proxy to serve).
	E2EState     string `json:"e2e_state,omitempty"`
	E2EAPIState  string `json:"e2e_api_state,omitempty"`
	E2ELastError string `json:"e2e_last_error,omitempty"`
}

type ControllerStatus struct {
	// GUID and Label identify which controller this status is for (empty on the
	// singular Controller field when no controller is configured yet).
	GUID         string        `json:"guid,omitempty"`
	Label        string        `json:"label,omitempty"`
	Configured   bool          `json:"configured"`
	Reachable    bool          `json:"reachable"`
	LastPollAt   string        `json:"last_poll_at,omitempty"` // RFC 3339
	Measurements []Measurement `json:"measurements,omitempty"`
	// RemoteAPIURL is the same value returned at controller registration (a
	// cloud-terminated host current relays no longer serve — see
	// ControllerConfigResponse); apps reach the relay away from home on
	// RemoteAPIE2EURL.
	RemoteAPIURL string `json:"remote_api_url,omitempty"`
	// RemoteE2EURL / RemoteAPIE2EURL — see ControllerConfigResponse.
	RemoteE2EURL    string `json:"remote_e2e_url,omitempty"`
	RemoteAPIE2EURL string `json:"remote_api_e2e_url,omitempty"`
	// Tunnel is THIS controller's own tunnel state (its ctrl + api proxy — the
	// E2E pair; "disabled" while it has none), so a single dead controller
	// proxy is attributable rather than hidden behind the headline worst-of-all
	// Tunnel. Additive — apps that ignore it are unaffected.
	Tunnel TunnelStatus `json:"tunnel"`
}

type Measurement struct {
	Type     string  `json:"type"`
	Value    float64 `json:"value"`
	Unit     string  `json:"unit"`
	Label    string  `json:"label"`
	Severity string  `json:"severity,omitempty"` // set only when a rule's effective band — an app override, or the controller's live control band — grades this type (the app's D-no-fallback decision); absent otherwise
}

type AlertsStatus struct {
	Active []ActiveAlert `json:"active"`
}

type ActiveAlert struct {
	// ControllerGUID attributes the alert to the controller it fired on. With
	// several controllers the aggregated alerts.active list is otherwise
	// ambiguous — two controllers can raise the same rule id.
	ControllerGUID  string  `json:"controller_guid"`
	RuleID          string  `json:"rule_id"`
	Kind            string  `json:"kind"`
	MeasurementType string  `json:"measurement_type,omitempty"`
	Severity        string  `json:"severity"`
	Value           float64 `json:"value,omitempty"`
	Since           string  `json:"since"` // RFC 3339
}

// ---- Alert rules (GET/PUT /v1/controllers/{guid}/alert-rules; PUT is a full replace) ----

// Alert rule kinds. The engine dispatches on Kind — that is the day-one
// extensibility seam for the future custom-alarm-events UI.
const (
	RuleKindMeasurementBand = "measurement_band"
	RuleKindStaleData       = "stale_data"
)

// AlertRule is one alert definition, persisted on the agent.
type AlertRule struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Enabled bool   `json:"enabled"`
	// Source is "default" for agent-seeded rules (re-derivable from the parity
	// bands) or "app" for app-synced overrides.
	Source string `json:"source"`

	// measurement_band fields.
	MeasurementType string             `json:"measurement_type,omitempty"`
	Bands           *bands.BandsConfig `json:"bands,omitempty"`
	// OkTolerance is the user's "tolerated deviation from setpoint" (in the
	// reading's own unit: pH units, mV). When the agent derives bands from the
	// controller's live config, the OK zone is setpoint ± OkTolerance; the
	// controller's own warn limits stay the hard min/max. Zero/absent means the
	// agent uses its researched per-type default. Ignored when Bands is set (an
	// explicit full override wins).
	OkTolerance float64 `json:"ok_tolerance,omitempty"`
	// DefaultOkTolerance is the relay's researched per-type default for this rule's
	// MeasurementType (alert.DefaultOkTolerance), surfaced read-only so the app can
	// DISPLAY it when OkTolerance is unset (0, meaning "use the relay's default").
	// Response-only: recomputed on GET, ignored on PUT; OkTolerance stays the one tunable value.
	DefaultOkTolerance float64  `json:"default_ok_tolerance,omitempty"`
	NotifySeverities   []string `json:"notify_severities,omitempty"` // subset of "warn","bad"
	DebouncePolls      int      `json:"debounce_polls,omitempty"`

	// stale_data fields.
	StaleAfterSeconds int64 `json:"stale_after_seconds,omitempty"`

	CooldownSeconds int64 `json:"cooldown_seconds,omitempty"`
	NotifyRecovery  bool  `json:"notify_recovery"`
}

// AlertRules is the GET/PUT /v1/controllers/{guid}/alert-rules payload. PUT is a full replace, but
// source=="default" rules are reconciled against the controller's preset at boot
// and at registration: dropping a default rule from the PUT list resets it to the
// factory default on the next reconcile rather than removing it permanently — to
// suppress a default durably, keep it in the list with enabled:false.
type AlertRules struct {
	Rules []AlertRule `json:"rules"`
}

// ---- Cloud API additions ----

// DeviceRegisterRequest is POST /devices/register (app-user auth, like /enroll).
type DeviceRegisterRequest struct {
	Platform string `json:"platform"` // "apns" | "fcm"
	Token    string `json:"token"`
	// Environment selects the APNs host per token ("sandbox" | "prod");
	// FCM tokens are always "prod".
	Environment string `json:"environment,omitempty"`
	// Locale selects the language of the push texts the cloud renders for this
	// token. Send the app's current UI language and re-register when it
	// changes. Format: a BCP 47 tag or POSIX/ICU locale name ("fr-CA", "nb_NO",
	// "en_US.UTF-8"); case is ignored, and anything from the first "." or "@"
	// on is dropped. The cloud stores only the primary language subtag
	// ("fr-CA" → "fr"), folding "no"/"nn" onto "nb" and "gsw"/"nds"/"bar" onto
	// "de".
	//
	// Supported set: "de", "en", "es", "fr", "it", "nb", "pl", "uk". Fallback:
	// a well-formed language outside that set (e.g. "pt") is stored as sent and
	// renders in English; a missing or malformed value is stored and rendered
	// as German. The cloud is authoritative for the supported set
	// (poolpilot-cloud push.SupportedLocales, documented in its
	// docs/app-bearer-contract.md §4), so this list may lag a newly added
	// language; the fallback is resolved at send time, so a newly added
	// language needs no re-registration.
	Locale string `json:"locale,omitempty"`
	// DeviceID is the agent-issued device id this phone received from the relay's
	// PairResponse.DeviceID (present since the multi-device round). Optional
	// and purely self-attributed: the app labels its own registration with
	// "this is device X" so the cloud can later revoke-by-device on
	// POST /devices/revoke-push. A client lying about it can only mislabel its
	// OWN tokens (the endpoint stays scoped to the caller's entitlement) — not
	// a trust boundary, so no server-side verification is needed. Omitted
	// (empty) leaves any previously-attached device_id untouched rather than
	// clearing it (see UpsertDevicePushToken's COALESCE-keep).
	DeviceID string `json:"device_id,omitempty"`
	// AttestChallenge is a fresh single-use nonce (POST /attest/challenge) the
	// iOS client embeds in the body it is about to App-Attest-assert-sign,
	// bounding how long a captured request stays replayable — see
	// poolpilot-cloud's internal/api/attestguard.go, which consumes it when
	// ATTEST_MODE is log or enforce. Empty/ignored when attestation is Off,
	// and on Android (Play Integrity's own per-request token supplies
	// freshness instead).
	AttestChallenge string `json:"attest_challenge,omitempty"`
}

// DeviceUnregisterRequest is POST /devices/unregister.
type DeviceUnregisterRequest struct {
	Platform string `json:"platform"`
	Token    string `json:"token"`
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
}

// DeviceTestRequest is POST /devices/test (app-user auth, like /devices/register):
// fires a localized test push to every registered device of the caller so the
// app can prove the pipeline end-to-end after setup.
type DeviceTestRequest struct {
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
}

// DeviceTestResponse reports the test fan-out outcome. delivered=0 with a 200
// means "no devices registered" — server-side problems are 503/500 instead.
type DeviceTestResponse struct {
	Delivered int `json:"delivered"`
	Failed    int `json:"failed"`
}

// ---- Device attestation (App Attest / Play Integrity; P2) ----
//
// These ride alongside the pre-existing bearer-gated endpoints (enroll,
// invites, devices/register|unregister|test): attestation
// binds a specific phone to an entitlement so that knowing/guessing an
// active App User ID is no longer sufficient (poolpilot-cloud's
// internal/api/devices.go's SECURITY comment). Staging is via ATTEST_MODE
// (off|log|enforce, default off) — see poolpilot-cloud's internal/attest and
// internal/api/attestguard.go.

// AttestChallengeResponse is POST /attest/challenge's body: a fresh,
// single-use, short-lived (server-enforced TTL) nonce. iOS folds it into the
// one-time App Attest key attestation's clientDataHash (AttestKeyRequest.
// Challenge) and, thereafter, into every gated request's body
// (AttestChallenge below) to bound how long a captured request stays
// replayable. This endpoint is intentionally UNauthenticated: the challenge
// alone proves nothing about the caller — it is the attestation/assertion
// that later consumes it which does the actual binding.
type AttestChallengeResponse struct {
	Challenge string `json:"challenge"`
	ExpiresAt string `json:"expires_at"` // RFC 3339
}

// AttestKeyRequest is POST /attest/keys (app-user auth, like /enroll): the
// one-time App Attest key registration that binds an iOS device's key to an
// entitlement. Attestation is the base64-encoded CBOR attestation object
// from DCAppAttestService.attestKey; Challenge is the exact value a prior
// POST /attest/challenge returned (consumed single-use here).
type AttestKeyRequest struct {
	AppUserID   string `json:"app_user_id"`
	KeyID       string `json:"key_id"`      // base64
	Attestation string `json:"attestation"` // base64
	Challenge   string `json:"challenge"`
}

// DevicePushRevokeRequest is POST /devices/revoke-push (relay bearer auth, like
// /controllers): the lost-phone flow. When the agent revokes a device (D9),
// it calls this so the removed phone's push tokens die with it, rather than
// continuing to receive pool alerts on a device the owner no longer controls.
// The call never gates the local revoke, but it is durable: the agent queues
// the report in the same state commit as the revoke and retries it on its
// poll tick, with backoff, until the cloud answers 2xx or a terminal 4xx,
// which is any 4xx except 401, 403, 408 and 429 (the cloud sends 400 for a
// body it cannot accept; 404/405 mean a control plane without the route).
// 401, 408, 429, 5xx and transport errors are retried with backoff, 403
// after a long delay. The cloud accepts this report from any tier, Pro or
// not; the only 403 left is "subscription revoked" for a household an admin
// revoked, which stays retryable in case the admin lifts it.
// Entries older than 30 days, or beyond the newest 50, are dropped with a log
// line, and a re-pair flushes the queue once under the old credentials and
// discards the rest (cloud.Client.ReportDeviceRemovals, FlushDeviceRemovals).
// A parked tunnel holds the queue only when the relay is parked as unknown or
// as admin-revoked (RelayReasonRevoked); a household suspended as lapsed or
// free still reports its removals.
// Scoped to the calling relay's own entitlement (resolved from its bearer, any
// tier), so this can never touch another entitlement's tokens.
// Idempotent: an unknown or already-invalidated device_id is still a 200.
//
// It is also the removal report for the device's cloud entry: the cloud drops
// the calling relay's link for this device_id and retires the linked bearer
// (membership, push, shared Pro) once it has no link left — see "Household:
// linking a paired device to its cloud entry". A device with no link (an
// older relay, a phone that never self-reported) only loses its push tokens,
// as before.
type DevicePushRevokeRequest struct {
	DeviceID string `json:"device_id"`
}

// AlertTransition describes what happened at a committed severity transition.
const (
	TransitionEnter    = "enter"
	TransitionRenotify = "renotify"
	TransitionRecover  = "recover"
)

// AlertRequest is POST /alerts (relay bearer auth, like /controllers). The cloud
// validates GUID ownership, dedupes, and fans out to the entitlement's devices.
//
// A 429 has three sources, told apart only by the body's "error" literal:
//
//   - "duplicate alert": an identical alert (controller, kind, measurement
//     type, severity, transition) was recorded within the last 5 minutes,
//     counted from arrival. The only 429 that settles an alert, and not always:
//     the earlier one can belong to a previous episode (alarm, all-clear, alarm
//     again). When the agent has since delivered different news for the rule, it
//     keeps the alert and sends it again after those 5 minutes.
//   - "alert rate exceeded": the relay's hourly alert budget is used up. The
//     alert was neither recorded nor pushed.
//   - "rate limited": the per-IP throttle in front of every route. The alert
//     never reached the handler.
//
// The agent keeps its queue and retries on the other two, and on a 429 with an
// unknown or missing body. So the cloud must not reword "duplicate alert", nor
// send it without such a recorded alert. Agents up to v1.2.0 drop the alert on
// any 429.
type AlertRequest struct {
	ControllerGUID  string  `json:"controller_guid"`
	RuleID          string  `json:"rule_id"`
	Kind            string  `json:"kind"`
	MeasurementType string  `json:"measurement_type,omitempty"`
	Severity        string  `json:"severity"` // "warn" | "bad" | "stale"
	Transition      string  `json:"transition"`
	Value           float64 `json:"value,omitempty"`
	Unit            string  `json:"unit,omitempty"`
	Label           string  `json:"label,omitempty"`
	// PoolLabel is the user's current pool name. The cloud composes push text
	// from it (falling back to its own controller row) so a rename on the
	// agent reaches notifications without a label-update endpoint.
	PoolLabel string `json:"pool_label,omitempty"`
	// OccurredAt (RFC 3339) is informational for the CLOUD — it dedupes on
	// received-at instead, to stay robust against relay clock skew. It is
	// load-bearing on the AGENT side, though (issue poolpilot-cloud#90):
	// internal/agent/cloud.Client.Drain reads it to drop a queued Enter/
	// Renotify that has gone stale (older than its alertStaleness bound)
	// rather than flush it as a late push once the queue resumes draining.
	OccurredAt string `json:"occurred_at,omitempty"`
}

// AlertResponse reports the fan-out outcome.
type AlertResponse struct {
	Delivered int `json:"delivered"`
	Failed    int `json:"failed"`
}

// ---- Push-source provisioning & subscription (free VIOLET-native push ingest
// API; see docs/free-violet-push-design.md).
//
// A push_source is one VIOLET box's ingest identity. It belongs to NO household
// and NO subscription tier: authorization on all five endpoints below is proof
// that the caller can read the box's own notification config, i.e. possession of
// the ingest secret (migration 0023). That is what makes the free tier
// identity-free — none of these requests carry an app bearer, and the server
// resolves no tenant for them.
//
// The flow the shapes are built for:
//
//  1. mint (PushSourceCreateRequest with no IngestID) hands back
//     {ingest_id, ingest_secret} once,
//  2. the app writes both into the VIOLET's notification config and READS THEM
//     BACK — the read-back is the proof the write landed and that the box will
//     hand the same values to the household's other phones,
//  3. only then does it subscribe (PushSourceSubscribeRequest), presenting the
//     secret it just read back.
//
// AttestChallenge still rides every request (see
// DeviceRegisterRequest.AttestChallenge's doc) and is consumed by the same
// attestation guard, now in its household-unbound form — bot defense on an
// unauthenticated route, not authorization.
//
// AppUserID is gone from all five: dead since the identity rework, and kept on
// the structs only until pool-apps stopped sending it. That happened in
// pool-apps#434 (shipped as pool-apps PR #455), which unblocked this — the fixture is
// owned there, so this repo could never move first.
//
// AttestKeyID + Attestation (issue poolpilot-cloud#92) are the iOS BOOTSTRAP, present on all
// five for the same reason AppBearerMintRequest carries them: under
// ATTEST_MODE=enforce, a per-request assertion requires an ALREADY-REGISTERED
// App Attest key (attestguard.go's verifyAppleAssertionGuard still does the
// GetAttestedDevice lookup even in requireAttestationUnbound's form — only the
// key-BINDING comparison is skipped), and the only pre-poolpilot-cloud#92 ways to register
// one required an app bearer, i.e. a household. That would have forced a
// relay-less VIOLET owner to mint one purely to use the one tier whose whole
// point is not needing to. So a first call from a fresh iOS install may carry
// the one-time attestation object here instead of a per-request assertion,
// and the server registers a HOUSEHOLD-LESS attested_device row (tenant_id
// NULL, migration 0024) from it — same mechanism as the mint's bootstrap
// (attestationBootstrap, poolpilot-cloud's internal/api/attest.go), same
// "both fields together or neither" rule, and the same clientDataHash
// preimage as AppBearerVoucherRedeemRequest's bootstrap:
// attestClientData(challenge, "")
// — no app_user_id to fold in on this identity-free surface either. See
// docs/attestation-app-contract.md.

// PushSourceCreateRequest is POST /push-sources: mints a brand-new push_source
// (no bearer, no household — see the section doc above), or, when IngestID and
// IngestSecret name an existing live source, rotates that source's secret
// in-place instead of creating a new row (the ingest_id is unchanged, only the
// secret is replaced and the old one is immediately invalidated).
type PushSourceCreateRequest struct {
	// Label is an optional display name for the source (e.g. "VIOLET").
	Label string `json:"label,omitempty"`
	// IngestID, when set, re-mints (rotates) this existing source's secret
	// instead of minting a new source. Empty mints a new push_source.
	IngestID string `json:"ingest_id,omitempty"`
	// IngestSecret authorizes the rotate branch: rotating is a write to an
	// existing source, so it needs the CURRENT secret, exactly like every
	// other operation on a live source. Ignored (and not required) when
	// IngestID is empty, because a mint has no prior source to prove access to.
	IngestSecret string `json:"ingest_secret,omitempty"`
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
	// AttestKeyID + Attestation — see the section doc's iOS bootstrap note
	// (issue poolpilot-cloud#92). Both together or neither.
	AttestKeyID string `json:"attest_key_id,omitempty"`
	Attestation string `json:"attestation,omitempty"`
}

// PushSourceCreateResponse is PushSourceCreateRequest's body: the ingest
// identity a VIOLET's notification config should be set to.
type PushSourceCreateResponse struct {
	IngestID string `json:"ingest_id"`
	// IngestSecret is returned exactly once, at mint/rotate time — the
	// control plane persists only its hash (idgen.HashToken) and can never
	// show the plaintext again. It is also the credential the app must present
	// on every later call about this source, so losing it means losing the
	// source (the app's recovery is to read it back out of the VIOLET, which is
	// where it also lives).
	IngestSecret string `json:"ingest_secret"`
	// Host is the Pushover-compatible ingest vhost (e.g.
	// "push.poolpilot.eu") the VIOLET's notification config should point at.
	Host string `json:"host"`
	// Path is always "/1/messages.json" (Pushover wire compatibility).
	Path  string `json:"path"`
	Label string `json:"label,omitempty"`
}

// PushSourceLookupRequest is POST /push-sources/lookup: the setup read-back
// confirmation (step 2 of the section doc's flow) and the app's "am I still
// subscribed, and when must I re-prove?" poll. Requires the secret like every
// other route here — the whole point of the call is to confirm that the pair the
// app just read out of the VIOLET is the pair the control plane holds.
type PushSourceLookupRequest struct {
	IngestID string `json:"ingest_id"`
	// IngestSecret is the box-access proof; a wrong one is answered exactly
	// like an unknown IngestID (Found=false), never distinguishably.
	IngestSecret string `json:"ingest_secret"`
	// DeviceID, when set, is checked against the source's subscriptions so
	// the response's Subscribed/ExpiresAt fields reflect THIS device
	// specifically.
	DeviceID string `json:"device_id,omitempty"`
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
	// AttestKeyID + Attestation — see the section doc's iOS bootstrap note
	// (issue poolpilot-cloud#92). Both together or neither.
	AttestKeyID string `json:"attest_key_id,omitempty"`
	Attestation string `json:"attestation,omitempty"`
}

// PushSourceLookupResponse answers PushSourceLookupRequest.
type PushSourceLookupResponse struct {
	// Found is false for an unknown ingest_id, a wrong secret AND a revoked
	// source, deliberately indistinguishably: the app's response to all three
	// is the same (re-provision the box), and distinguishing them would make
	// this endpoint a credential oracle.
	Found bool   `json:"found"`
	Label string `json:"label,omitempty"`
	// Subscribed reports whether PushSourceLookupRequest.DeviceID currently
	// holds an UNEXPIRED subscription to this source. Always false when
	// DeviceID was omitted from the request.
	Subscribed bool `json:"subscribed"`
	// ExpiresAt is the RFC3339 deadline by which this device must re-prove the
	// secret or stop receiving (see PushSourceSubscribeResponse.ExpiresAt).
	// Present only while a subscription row for DeviceID still exists — a
	// teardown deletes the row outright, so an absent ExpiresAt means only "no
	// live subscription for this device" and is deliberately indistinguishable
	// between "never subscribed" and "subscription torn down". A PAST
	// ExpiresAt next to Subscribed==false isn't a distinct signal either — it
	// is just a lapsed row the janitor hasn't swept yet.
	ExpiresAt string `json:"expires_at,omitempty"`
}

// PushSourceRevokeRequest is POST /push-sources/revoke: the hard cut. Kills the
// source for every subscriber at once, which is the answer to a handover or a
// sale — as opposed to a rotate (PushSourceCreateRequest with IngestID), which
// only invalidates the old secret and leaves live subscriptions running to their
// TTL. No dedicated response type — it answers with just a status code,
// mirroring DeviceUnregisterRequest's shape.
type PushSourceRevokeRequest struct {
	IngestID string `json:"ingest_id"`
	// IngestSecret is the box-access proof — see the section doc.
	IngestSecret string `json:"ingest_secret"`
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
	// AttestKeyID + Attestation — see the section doc's iOS bootstrap note
	// (issue poolpilot-cloud#92). Both together or neither.
	AttestKeyID string `json:"attest_key_id,omitempty"`
	Attestation string `json:"attestation,omitempty"`
}

// PushSourceSubscribeRequest is POST /push-sources/subscribe AND POST
// /push-sources/unsubscribe — the identical shape serves both, differing only
// in which endpoint it's posted to.
//
// Subscribe is also RENEW: re-posting the same body slides the subscription's
// TTL forward (the server cannot and need not tell the two apart). Unsubscribe
// ignores everything below DeviceID.
type PushSourceSubscribeRequest struct {
	IngestID string `json:"ingest_id"`
	// IngestSecret is the authorization: access to the box IS the right to
	// receive its notifications (docs/free-violet-push-design.md). Verified server-side against
	// the stored hash — a client that merely claims to have checked the
	// credentials is not an authorization boundary.
	IngestSecret string `json:"ingest_secret"`
	// DeviceID is the app-generated stable device identity, the same value
	// the app uses in device_push_token registration (see
	// DeviceRegisterRequest.DeviceID's doc) — never a trust boundary. It is the
	// subscription's key, so a phone whose push token rotates updates its own
	// row instead of leaving a second one behind.
	DeviceID string `json:"device_id"`
	// Platform and Token are the delivery target, carried here rather than
	// looked up from device_push_token: a free VIOLET subscriber need not have a
	// household, and therefore need not have a registered token row at all.
	// Same vocabulary as DeviceRegisterRequest ("apns" | "fcm").
	Platform string `json:"platform,omitempty"`
	Token    string `json:"token,omitempty"`
	// Environment selects the APNs host per token ("sandbox" | "prod"); FCM
	// tokens are always "prod". Same defaulting as DeviceRegisterRequest.
	Environment string `json:"environment,omitempty"`
	// Locale is the app's current UI language, accepted and normalized
	// exactly like DeviceRegisterRequest.Locale: the primary language subtag
	// is stored; supported set "de", "en", "es", "fr", "it", "nb", "pl", "uk";
	// a well-formed unsupported language resolves to English, a missing or
	// malformed one to German. The cloud is authoritative for the set, so this
	// list may lag a newly added language. Today the cloud renders no text of
	// its own for a subscription (a VIOLET push carries the controller's title
	// and message verbatim), so the stored value only takes effect once it
	// does. Refreshed on every renewal, so a language change propagates on the
	// next re-proof.
	Locale string `json:"locale,omitempty"`
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
	// AttestKeyID + Attestation — see the section doc's iOS bootstrap note
	// (issue poolpilot-cloud#92). Both together or neither.
	AttestKeyID string `json:"attest_key_id,omitempty"`
	Attestation string `json:"attestation,omitempty"`
}

// PushSourceSubscribeResponse answers POST /push-sources/subscribe. It exists
// so the renewal deadline is a SERVER fact the app is told, not a client
// assumption about a TTL constant it hard-codes.
type PushSourceSubscribeResponse struct {
	// ExpiresAt is when this subscription stops delivering (RFC3339). Slid
	// forward by every successful subscribe/renew.
	ExpiresAt string `json:"expires_at"`
	// RenewAfter is the EARLIEST the app should re-prove — deliberately not a
	// deadline sitting just before ExpiresAt. It lands a short floor after the
	// subscribe (30 d against a 180 d TTL today), so the renewal opportunity
	// window is most of the subscription's life and a device that only reaches
	// the network occasionally still lands inside it. Renewing at the first
	// foreground at or after this instant is the intended client behaviour: one
	// idempotent request, and it slides ExpiresAt a full TTL forward.
	//
	// The app must schedule that renewal off this value rather than off its
	// push-registration path — registrations only happen when the platform token
	// rotates, which can be never (see pushsources.go's subscriptionTTL and
	// subscriptionRenewFloor docs for why that distinction is load-bearing).
	RenewAfter string `json:"renew_after"`
}

// ---- Store proof of possession (rc-id bind gate) ----

// StoreProof is the store-signed proof of subscription possession. Its
// app-facing contract is defined in docs/rc-claim-app-contract.md §2 and
// docs/app-bearer-contract.md §2 in poolpilot-cloud (rewritten there in the
// cloud stage of this fan-out, not by this relay-wire change). Exactly one of
// AppleJWS / PlayPurchaseToken is set, agreeing with Platform. The server
// requires it whenever the id being bound carries a store-backed subscription
// in RevenueCat (the bind predicate); clients attach it opportunistically
// whenever the device can produce one.
type StoreProof struct {
	Platform          string `json:"platform"`                      // "ios" | "android"
	AppleJWS          string `json:"apple_jws,omitempty"`           // raw StoreKit 2 Transaction JWS
	PlayPurchaseToken string `json:"play_purchase_token,omitempty"` // raw Play Billing purchase token
}

// ---- App bearer (ownership proof; issue poolpilot-cloud#26 IDOR / poolpilot-cloud#25 ownership / poolpilot-cloud#35A) —
// see docs/app-bearer-contract.md, the byte-level authority for this pair.
//
// The app mints a control-plane bearer ONCE — the mint CREATES a household
// (0020_tenant_identity.sql) and returns its founding owner bearer — and
// thereafter sends it as "Authorization: Bearer <app_bearer>" on the gated
// endpoints in that doc's §4, instead of relying on the client-supplied
// app_user_id in the body alone. The plaintext is shown exactly once, at mint
// (or add-device, or voucher redeem); the server persists only its hash
// (idgen.HashToken).
//
// The TOFU claim this comment used to describe is GONE, along with the
// "app_user_id already claimed" 409 it produced: nothing a client sends names its
// own household, so there is no id to claim and no first-claim to win. The mint's
// surviving 409 is the 1:1 rc-link conflict (see AppBearerMintRequest).

// AppBearerMintRequest is POST /app-bearer (any-tier, like /attest/keys — an
// admin-revoked household is the only one rejected): CREATES a household and
// mints its founding owner bearer. AppUserID is the RevenueCat id to bind to
// the new household as its rc link — no longer an identity the caller claims,
// only the handle the entitlement checker will be asked about (see
// 0020_tenant_identity.sql). AttestChallenge/Platform ride the same wire shape
// whether or not ATTEST_MODE is enforcing anything yet (see
// DeviceRegisterRequest.AttestChallenge's doc); at ATTEST_MODE=off only
// AppUserID is required.
type AppBearerMintRequest struct {
	AppUserID string `json:"app_user_id"`
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc. In
	// the iOS bootstrap below it is the nonce the ONE-TIME attestation commits
	// to, exactly as AttestKeyRequest.Challenge is; otherwise it is the
	// per-request assertion's nonce, like everywhere else. Single-use either
	// way.
	AttestChallenge string `json:"attest_challenge,omitempty"`
	// Platform is audit-only ("ios" | "android"); never gates behavior here.
	Platform string `json:"platform,omitempty"`
	// AttestKeyID + Attestation are the iOS BOOTSTRAP: a brand-new install has
	// no App Attest key registered yet and cannot register one first —
	// /attest/keys requires a bearer, which is precisely what this call
	// issues. So the first mint may carry the one-time attestation object
	// instead of a per-request assertion, and the server registers the key
	// against the household it creates, in the same transaction. Both fields
	// together or neither; base64-standard, and the SAME clientDataHash
	// preimage as AttestKeyRequest (docs/attestation-app-contract.md §1.1), so
	// the app reuses its existing attestation code path verbatim. Ignored at
	// ATTEST_MODE=off — nothing verifies them there and no verifier is
	// configured to register from.
	AttestKeyID string `json:"attest_key_id,omitempty"`
	Attestation string `json:"attestation,omitempty"`
	// StoreProof — see StoreProof's doc. Omitempty: a proof-free bind is legal
	// (a free-tier or promotional id has nothing to prove possession of); the
	// server's bind predicate decides whether its absence is refused.
	//
	// POST /app-bearer/add-device reuses this same request struct but binds
	// nothing (add-device only rotates the caller's own bearer) — this field
	// is IGNORED on that route.
	StoreProof *StoreProof `json:"store_proof,omitempty"`
}

// AppBearerMintResponse is AppBearerMintRequest's body, and also POST
// /app-bearer/add-device's: AppBearer is the 64-hex plaintext bearer,
// returned exactly once (mirrors PushSourceCreateResponse.IngestSecret and
// redeem's frpc_token) — persist it immediately, it is never retrievable
// again.
//
// TenantID is the household this bearer belongs to: the server-minted opaque
// UUID that is the durable identity now. The client stores it ALONGSIDE the
// bearer, not instead of it — it is not a credential and proves nothing on its
// own; it exists so the app can tell "I am still the same household" from "I
// have silently forked into a new one" when its RevenueCat id changes under
// it. Role is "owner" or "member" and tells the UI which household-management
// affordances to show; the server enforces the distinction itself and never
// trusts a client's copy of it.
//
// AppUserID echoes the bound rc link. Empty when the household has no rc
// link, and — since the cloud's guest-echo suppression fix
// (docs/app-bearer-contract.md §2/§3/§7 in poolpilot-cloud) — also empty on
// any MEMBER-role mint or redeem: a joining or rotating guest never rc-links,
// so it has no legitimate use for the household OWNER's RevenueCat id. An
// OWNER-role mint (the founding mint, an owner's own add-device rotation, or
// the recovery ceremony's redeemed-voucher leg) keeps the echo, since it is
// that household's own link.
type AppBearerMintResponse struct {
	AppBearer string `json:"app_bearer"`
	AppUserID string `json:"app_user_id"`
	TenantID  string `json:"tenant_id"`
	Role      string `json:"role"`
}

// ---- Household: membership ----

// MemberDeviceInfo is one live app bearer (device install) acting as a
// household member, nested inside MemberInfo.Devices by GET /tenant/members
// (owner-only).
//
// What is deliberately NOT here: no device name, no push token, no token hash,
// nothing that identifies a PERSON. The anonymity constraint runs through this
// whole design — the control plane collects no user data — so a household list
// can only ever show what the schema already holds for its own operation.
// Platform ("ios" | "android") is included because it is already collected as
// an audit tag and is the only thing that lets a user tell two entries apart in
// the UI; Label is not, because it is an internal minting marker ("add-device"),
// not something a user chose or should be shown.
type MemberDeviceInfo struct {
	// BearerID is the app_bearer row's opaque UUID. Not a credential: it
	// authorizes nothing on its own and is only ever accepted from an owner of
	// the same household.
	BearerID string `json:"bearer_id"`
	Platform string `json:"platform,omitempty"`
	// CreatedAt / LastSeenAt are RFC 3339. LastSeenAt is absent for a bearer
	// that was minted but never used — which is exactly what the UI wants to
	// show differently from an idle device, and what the stale-household
	// janitor's recency guard also keys on.
	CreatedAt  string `json:"created_at"`
	LastSeenAt string `json:"last_seen_at,omitempty"`
	// Current marks the entry belonging to the bearer that made THIS request, so
	// the UI can label "this device" and warn before an owner revokes or demotes
	// itself. Mirrors DeviceInfo.Current on the agent's own device list.
	Current bool `json:"current"`
	// RelayDevices lists the relay device records this bearer is linked to
	// (see "Household: linking a paired device to its cloud entry"): one entry
	// per relay that paired this phone. A LIST because one bearer can be
	// behind several relays' devices — an owner's bearer mints the enrollment
	// code for every relay it adds to the household, so each relay's founding
	// device links to the same bearer. Lets the app match a household entry to
	// a "Paired devices" entry. Absent for a bearer with no link (paired by an
	// older relay and not yet self-reported via POST /app-bearer/relay-device,
	// or minted outside a relay ceremony).
	RelayDevices []MemberRelayDevice `json:"relay_devices,omitempty"`
}

// MemberRelayDevice is one link between an app bearer and a relay's device
// record: the relay (RelayID, the control plane's opaque relay row id — the
// same id MemberInfo.RelayIDs and CloudControllerInfo.RelayID carry) and the
// relay-local device id it paired the phone under (the id that relay lists in
// GET /v1/devices as DeviceInfo.DeviceID). Opaque, relay-scoped labels;
// neither identifies a person.
type MemberRelayDevice struct {
	RelayID       string `json:"relay_id"`
	RelayDeviceID string `json:"relay_device_id"`
}

// MemberInfo is one PERSON of the household — a role, a per-relay scope, and
// the devices that act as them — as listed by GET /tenant/members
// (owner-only). Replaces the earlier one-row-per-bearer shape: a household
// member with two installs used to surface as two indistinguishable rows;
// now they group under one MemberID with a Devices list.
//
// Same anonymity constraint as MemberDeviceInfo: no name, no token, no hash —
// MemberID identifies a slot in this household's roster, nothing more. The
// role and revoke routes take MemberID in their URL, the same way they used
// to take a bearer's BearerID.
type MemberInfo struct {
	MemberID string `json:"member_id"`
	Role     string `json:"role"` // "owner" | "member"
	// CreatedAt is RFC 3339 — when this member joined the household (the mint of
	// its earliest bearer).
	CreatedAt string `json:"created_at"`
	// RelayIDs is a member's per-relay scope (0032_app_bearer_relay.sql's
	// per-relay guest ACL, re-keyed by 0033_household_member.sql to the
	// member): the relays they were invited to. It lives on the
	// member, not the device — every device under this MemberID inherits it
	// by virtue of belonging to the member, nothing is copied per-device.
	// Omitted for an owner, who is unrestricted. A member always holds at
	// least one relay here — the voucher redeem seeds it, a demotion
	// snapshots the household's — so an absent or empty relay_ids on a
	// MEMBER is never "unrestricted": it is a bug or a fully-evicted guest,
	// which the scope join reads as "sees nothing", never tenant-wide.
	RelayIDs []string `json:"relay_ids,omitempty"`
	// Devices is never nil on the wire — a member with no live bearer is not
	// listed at all — and the producer allocates rather than marshalling a bare
	// null, so a strict client can decode it as a non-optional list.
	Devices []MemberDeviceInfo `json:"devices"`
	// RevokedAt is reserved for a future filter/history view; the roster lists
	// live members only today, so this is always empty on the wire.
	RevokedAt string `json:"revoked_at,omitempty"`
}

// MembersResponse is GET /tenant/members' body. An object rather than a bare
// array (same reasoning as ControllerListResponse) so it can grow fields
// without breaking clients.
type MembersResponse struct {
	Members []MemberInfo `json:"members"`
}

// MemberRoleRequest is POST /tenant/members/{member_id}/role (owner-only):
// grant the owner role to a member, or hand it back.
//
// ADDITIVE grant, never a transfer (docs/app-bearer-contract.md §3): promoting a member
// does not demote the promoter. A single-owner transfer model would add a
// lock-out failure mode — the owner's phone dying mid-hand-over — and buy no
// security, since physical access to the relay already recovers the role. The
// one invariant the server enforces is that a household never reaches zero
// owners; an attempt to demote the last one is refused with 409.
type MemberRoleRequest struct {
	Role string `json:"role"` // "owner" | "member"
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
}

// MemberRevokeRequest is the OPTIONAL body of DELETE
// /tenant/members/{member_id} (owner-only). The route needs no input beyond the
// URL; the body exists so this mutation can carry the same attestation guard as
// every other one — that guard verifies an iOS assertion over the exact request
// bytes, so a body-less request simply cannot be attested. A DELETE with a body
// is unusual but legal, and it was the better of the two options: the
// alternative was a POST /tenant/members/{id}/revoke whose verb contradicts the
// resource-shaped URL for no gain. Omitting it entirely is fine at
// ATTEST_MODE=off.
type MemberRevokeRequest struct {
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
}

// ---- Household: rc link ----

// RcLinkRequest is POST /tenant/rc-link (app-bearer authed, ANY role): it
// re-points the CALLER'S OWN household at a RevenueCat app_user_id. The client
// calls it whenever Purchases.appUserID no longer matches the id it last
// synced — a reinstall, a restore, a RevenueCat alias merge — so the household
// keeps its entitlement across an id the payment provider is free to rewrite.
//
// Deliberately any-role rather than owner-only: a MEMBER's restore may
// legitimately carry the household's purchase (whoever pays is not always the
// founding device), and this route changes nothing but which id the status
// oracle is asked about. It grants no household powers.
//
// AppUserID is REQUIRED — this route only ever BINDS. There is deliberately no
// client-driven unbind: releasing a link is the janitor's job (an idle,
// relay-less household releases it after 30 days, see internal/prune) precisely
// so a client cannot free a binding on demand and hand it to another household.
type RcLinkRequest struct {
	AppUserID string `json:"app_user_id"`
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
	// StoreProof — see StoreProof's doc. Consulted only on a CHANGE call (a
	// bind of a fresh id); the every-launch no-op re-send of the id already
	// held stays proof-free — no predicate, so it never grows a store round
	// trip.
	StoreProof *StoreProof `json:"store_proof,omitempty"`
}

// RcLinkResponse answers RcLinkRequest.
//
// Changed reports whether this call actually re-bound anything. Re-sending the
// id the household already holds answers Changed=false, costs no rate-limit
// budget and makes no RevenueCat round trip — which is what lets the app call
// this unconditionally on every launch instead of having to remember whether it
// already did.
//
// RcStatus is the household's STORED status after the bind ("active" | "free" |
// "lapsed" | "revoked"), not a live entitlement answer: when the post-bind
// RevenueCat re-check cannot be reached the field carries the pre-existing
// value and the hourly reconcile sweep heals it. Advisory, for UI only — every
// gated route re-decides entitlement for itself and never trusts this.
type RcLinkResponse struct {
	TenantID  string `json:"tenant_id"`
	AppUserID string `json:"app_user_id"`
	RcStatus  string `json:"rc_status"`
	Changed   bool   `json:"changed"`
}

// ---- Household: status (member entitlement) ----
//
// The relay device itself does NOT serve this endpoint — these two types live
// here only because this package is the shared JSON contract cloud imports as
// a versioned Go dependency, pinned to a released tag (see this repo's
// CLAUDE.md "Cross-repo" section and the package doc comment above); a later
// cloud PR serves POST /tenant/status and a later app PR calls it (pool-apps#9,
// the household-member-entitlement work).

// TenantStatusRequest is POST /tenant/status (app-bearer authed, ANY role —
// the whole point is that a MEMBER can ask this about its own household,
// exactly like RcLinkRequest above). The bearer alone identifies the caller
// and the household; the body exists only to carry the attestation challenge
// — same reason ControllerListRequest above is a POST rather than a GET.
type TenantStatusRequest struct {
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
}

// TenantStatusResponse answers TenantStatusRequest: it lets a household
// MEMBER's device learn whether its household is entitled and what role the
// calling bearer holds, so the app can grant "Pro via household" without ever
// checking the device's own subscription.
//
// Entitled is the cloud's tenant.Entitled() for the caller's household — comp
// (complimentary) entitlements included, the same check every other gated
// route already applies, never a client-supplied flag. TenantID and Role
// mirror AppBearerMintResponse's fields of the same name, but this is a live
// re-decide on every call rather than the mint's one-time echo, so a household
// upgrade or a role change is visible on the member's very next call — no new
// bearer required.
type TenantStatusResponse struct {
	TenantID string `json:"tenant_id"`
	Role     string `json:"role"`
	Entitled bool   `json:"entitled"`
}

// ---- Household: invites, vouchers, recovery ----
//
// The join ceremony in one line: an OWNER mints an invite code (InviteMintRequest)
// and hands it over in person; the joining phone carries it to the household's
// relay and runs the LAN pairing ceremony; the RELAY exchanges it for a voucher
// (DeviceVoucherRequest, frpc-authed) and returns that voucher inside the pair
// response; the phone trades the voucher for its own member bearer
// (AppBearerVoucherRedeemRequest).
//
// The indirection is the point (docs/app-bearer-contract.md §3): a code is NEVER redeemable
// remotely. Every step needs something the previous one cannot supply on its
// own, so a leaked invite code is worthless without physical presence at the
// pool, and a leaked voucher is worthless without the relay having already
// consumed a live invite for it.

// InviteMintRequest is POST /invites (owner-only, subscription-gated): the
// household's owner mints a single-use code for someone joining it.
//
// It carries no target, no name and no contact detail — the anonymity
// constraint again. The code IS the whole invite, handed over in person as a QR
// with an 8-character Crockford-Base32 fallback beneath it (idgen.EnrollmentCode,
// the same shape enrolment already uses).
//
// It also carries no agent_id, deliberately breaking with the device-code
// ceremony it replaces (which bound a code to one relay as defence in depth
// against an honest mis-redeem). Under the invite flow the equivalent check is
// both stronger and authenticated: the redeeming relay proves its household
// with its frpc_token, and the cloud refuses an invite belonging to a different
// one. Binding to a single relay on top would also be wrong — a household with
// two relays should be able to admit a member at either.
type InviteMintRequest struct {
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
}

// InviteMintResponse carries the freshly minted invite code and its expiry.
// The plaintext is returned exactly once and never stored (only its sha256 is,
// like every other one-time code here); ExpiresAt lets the owner's UI show a
// countdown rather than leaving the member to discover the expiry at the relay.
type InviteMintResponse struct {
	InviteCode string `json:"invite_code"`
	ExpiresAt  string `json:"expires_at"` // RFC 3339
}

// DeviceVoucherRequest is POST /device-vouchers, authenticated by the RELAY's
// frpc_token — the agent calls it in the middle of a LAN pairing ceremony, and
// it is the only route that mints an app_bearer_voucher.
//
// Exactly one of the two modes must be set:
//
//   - InviteCode — the JOIN mode. The cloud consumes the invite (single-use,
//     TTL-bounded, and only if it belongs to this relay's household) and mints a
//     voucher with role "member".
//   - Recovery — the OWNER-RECOVERY mode, and the more consequential of the two:
//     no invite is involved, and the voucher carries role "owner". What
//     authorizes it is possession of the relay's frpc_token, which the agent
//     never hands out and which lives only in its state file — so holding it
//     means root on the relay, i.e. exactly the physical/console access
//     docs/pairing-trust.md already declares the out-of-band trust root. The
//     agent additionally verifies its own one-time recovery code (printed by
//     `poolpilot-relay show-recovery`) before it ever calls this, but that check
//     is agent-local by design: the cloud cannot verify it, and pretending
//     otherwise would be theatre.
//
// Role is NOT accepted from the caller as a free-form field for that reason —
// "recovery" is a boolean whose one meaning is spelled out here, so no request
// can ever ask for a role by name.
//
// DeviceID is the relay-local id of the device this ceremony is pairing — the
// id the relay will persist and answer as PairResponse.DeviceID, minted before
// this call so the cloud can record it on the voucher and carry it onto the app
// bearer the voucher mints (see "Household: linking a paired device to its
// cloud entry" below). It is what lets
// POST /devices/revoke-push, which already reports a removed device by this
// id, find the household entry behind it. Optional: an older relay omits it,
// and a voucher without it mints a bearer with no link — which the cloud
// counts as a legacy pairing (poolpilot-cloud#281), so that phone may report
// its relay device itself via AppBearerRelayDeviceRequest — on any relay where
// it does not already hold a ceremony link. It is
// an opaque, relay-scoped label, not a credential — it authorizes nothing, and
// the cloud must only ever look it up under the relay that sent it.
//
// Two refusals leave the invite (or the recovery code) UNCONSUMED, and both
// are 409s told apart by their {"error": ...} body: "too many live vouchers"
// (this relay holds its live vouchers — transient, minutes) and "too many
// active bearers" (the household holds its maximum of live app bearers,
// poolpilot-cloud#278 — lasting until a device is removed). A relay up to
// v0.12.0 reads both as the first; later ones answer the phone with distinct
// LAN codes (voucher_quota, household_device_quota).
type DeviceVoucherRequest struct {
	InviteCode string `json:"invite_code,omitempty"`
	Recovery   bool   `json:"recovery,omitempty"`
	DeviceID   string `json:"device_id,omitempty"`
	// PairingProof is PairRequest.PairingProof, forwarded byte for byte from
	// the phone's pair request in either mode (poolpilot-relay#117). The relay
	// never interprets, logs or stores it, and omits the key when the phone
	// sent none, so an older cloud sees the exact body it always did.
	//
	// At the cloud, an accepted proof (unexpired, unused, of THIS relay's
	// household, still standing for a live bearer) skips the "too many active
	// bearers" cap and binds the voucher to that bearer, so the redeem must
	// present it. Any other proof is ignored: the call behaves as if none had
	// been sent. A refusal (either 409 above) leaves the proof unconsumed. The
	// cloud's app-bearer contract (§3, "Pairing another relay at the cap") has
	// the full rule.
	PairingProof string `json:"pairing_proof,omitempty"`
}

// DeviceVoucherResponse is the voucher the relay forwards to the joining phone
// inside PairResponse. Voucher is a 64-hex single-use token, returned once and
// stored only as a hash; Role is what it will mint ("member" | "owner") and is
// echoed so the agent can log which ceremony ran, never so a client can choose.
type DeviceVoucherResponse struct {
	Voucher   string `json:"voucher"`
	Role      string `json:"role"`
	ExpiresAt string `json:"expires_at"` // RFC 3339
}

// AppBearerVoucherRedeemRequest is POST /app-bearer/redeem-voucher: the joining
// (or recovering) phone trades the relay-brokered voucher for its own app
// bearer in the household the voucher names.
//
// The voucher is the entire authorization, which is why it is single-use,
// short-TTL and hash-only at rest, and the body carries no app_user_id. The
// ROLE comes from the stored voucher row (on a reuse, below, the higher of
// that and the role the member already holds) and never from this body — a
// member voucher cannot be talked into minting an owner.
//
// Optional existing bearer: an install that is already in the voucher's
// household (it pairs another of that household's relays) may present its
// app bearer for that household in an Authorization: Bearer header. The
// struct is unchanged. The bearer is an addition to the voucher, never a
// substitute: the voucher must still be valid and is still consumed, and the
// bearer only decides which household entry the ceremony lands on — the cloud
// links the new relay device to that bearer and hands it back unchanged
// instead of minting a second one. Without the header (an older app, a fresh
// install, or an empty header or "Bearer " with no token, which count as
// absent) the cloud mints a fresh bearer as before. A bearer of another
// household is refused with 409, and an unknown or revoked one with 409
// "app bearer unknown"; both are refused before the voucher is consumed, so
// the phone can retry the same voucher with another bearer or with none. An
// Authorization header that is not exactly one Bearer credential is refused
// with 400. The cloud's app-bearer contract has the full table.
//
// It answers with AppBearerMintResponse, the same shape POST /app-bearer does,
// so the client stores {bearer, tenant_id, role} identically however it arrived.
type AppBearerVoucherRedeemRequest struct {
	Voucher string `json:"voucher"`
	// Platform is audit-only ("ios" | "android"), as at mint.
	Platform string `json:"platform,omitempty"`
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
	// AttestKeyID + Attestation are the iOS BOOTSTRAP, for the same reason
	// AppBearerMintRequest carries them: a phone joining a household is usually
	// a brand-new install with no registered App Attest key and no bearer to
	// register one with, so it may present the one-time attestation object here
	// and have the key bound to the household this call admits it to. An
	// install that presents an existing bearer (above) is attested the same
	// way: the bearer does not replace attestation. Both together or neither.
	//
	// One cross-repo detail the app must mirror: the clientDataHash preimage is
	// attestClientData(challenge, "") — this route has no app_user_id to fold in,
	// unlike the mint. See docs/attestation-app-contract.md.
	AttestKeyID string `json:"attest_key_id,omitempty"`
	Attestation string `json:"attestation,omitempty"`
}

// PairingProofRequest is POST /app-bearer/pairing-proof (app-bearer authed,
// any role, any tier, attestation-guarded and household-bound). The bearer
// alone names the household entry the proof will stand for; the body exists
// only to carry the attestation challenge, like TenantStatusRequest. An empty
// body is valid. The relay never calls this route: the phone does, right
// before the POST /v1/pair the proof is for (PairRequest.PairingProof).
type PairingProofRequest struct {
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
}

// PairingProofResponse answers PairingProofRequest. PairingProof is returned
// once and stored at the cloud only as its hash: opaque (64 lowercase hex
// today, but clients must not rely on the format), single-use, valid for
// minutes, and replaced by the bearer's next mint. The phone hands it to the
// relay in PairRequest.PairingProof; the relay forwards it in
// DeviceVoucherRequest.PairingProof.
type PairingProofResponse struct {
	PairingProof string `json:"pairing_proof"`
	ExpiresAt    string `json:"expires_at"` // RFC 3339
}

// ---- Household: linking a paired device to its cloud entry ----
//
// Every phone paired with a relay holds two identities: the relay's local
// device record (state.Device, its id the PairResponse.DeviceID) and a cloud
// app bearer (its household membership, push registrations and shared Pro).
// Removing the device under the relay's "Paired devices" (DELETE
// /v1/devices/{id}) must also clean up the cloud side, and the relay already
// reports the removal by device id (POST /devices/revoke-push, see
// DevicePushRevokeRequest). What was missing is the cloud knowing which bearer
// that id belongs to. The relay therefore sends the id it is about to persist
// on every ceremony that hands a phone a bearer: DeviceVoucherRequest.DeviceID
// (invite join, owner recovery) and EnrollRedeemRequest.DeviceID (the founding
// pairing). A bearer that got no device id this way is a legacy pairing and
// may self-report its relay device via AppBearerRelayDeviceRequest: one paired
// before the relay sent the id, one paired through a relay that still does
// not (an older relay — the cloud has counted these since
// poolpilot-cloud#281), and an add-device rotation of either (it inherits
// its parent bearer's standing).
//
// The cloud keys a link by (relay, device id) — never by device id alone — and
// one bearer can hold several links: an owner's bearer mints the enrollment
// code for every relay it adds to the household, so every relay's founding
// device links to that same bearer. A removal reported by one relay therefore
// removes THAT relay's link; the bearer itself (with its membership) is retired
// only once it has no link left, so removing a phone from relay B never logs it
// out of relay A.

// EnrollRedeemRequest is POST /enroll/redeem (unauthenticated — the one-time
// enrollment code is the authorization): the relay redeems the code the
// founding phone minted (POST /enroll, app-bearer auth) and receives its
// per-relay credentials. Introduced as a named type for the device link; Code
// and AgentID are the body the relay has always sent (see the agent's
// cloud.Client.Redeem for what agent_id does and does not defend against).
//
// DeviceID is the relay-local id of the founding phone's device record, minted
// before the redeem. The cloud links it to the app bearer that minted the
// enrollment code — the founding phone's own — so a later revoke-push for this
// id finds it. Optional, omitted by older relays.
type EnrollRedeemRequest struct {
	Code     string `json:"code"`
	AgentID  string `json:"agent_id"`
	DeviceID string `json:"device_id,omitempty"`
}

// AppBearerRelayDeviceRequest is POST /app-bearer/relay-device (app-bearer
// auth): the calling phone reports the relay-local device id it was paired
// under on one relay (its PairResponse.DeviceID there), so the cloud can link
// its bearer to that relay device the way a fresh ceremony now does at
// broker / redeem time. RelayID names the relay — the control plane's relay
// row id, as the app learns it from POST /controllers/list
// (CloudControllerInfo.RelayID) — because the bearer is household-wide and the
// household can have several relays; the cloud must refuse a relay that is not
// in the caller's household. A phone paired with several relays calls it once
// per relay. A repeated call for the same relay replaces that relay's link; it
// never touches the bearer's links to other relays.
//
// Writing a link is TRANSITIONAL and only for legacy pairings — bearers
// minted without a relay device id, because the relay did not send
// DeviceVoucherRequest.DeviceID / EnrollRedeemRequest.DeviceID (it predates
// them, or is an older relay still in the field, including pairings made
// through such a relay after the link existed), plus add-device rotations of
// such a bearer. That write path is planned for removal 6–12 months after it
// ships, once those pairings have aged out. The request shape is unchanged.
//
// The cloud's answers (the response body is not a wire type here; see the
// cloud's app-bearer contract for the authoritative table):
//   - 200: on a newer cloud the caller is now linked for this device on this
//     relay, and "source" says how: {"ok":true,"source":"ceremony"} when the
//     reported relay and device id are already linked to the caller's own
//     bearer by a pairing ceremony (nothing is written; any bearer, legacy or
//     not, gets this, so the app can use the call to confirm its link), or
//     {"ok":true,"source":"self_reported"} when the call wrote the caller's
//     legacy self-report. An older cloud answers a plain {"ok":true}, also
//     when it wrote nothing (see the next-but-one entry), so a 200 without
//     "source" does not prove a link.
//   - 409 "not a legacy pairing": the caller is not a legacy pairing, or
//     already holds a ceremony link on that relay; a newer
//     cloud answers it only when the reported device is not also
//     ceremony-linked to the caller there. Retrying does not help.
//   - 409 "relay device not linked" (newer cloud): the caller is a legacy
//     pairing, but the reported device id is already held by another link,
//     so the caller has none. An older cloud answers this case with a plain
//     200 and writes nothing.
//   - 400 for a body it cannot accept, 404 "unknown relay" for a relay that
//     is not live in the caller's household (or, for a guest, not in its
//     scope).
//
// Known gap, accepted for a transitional route: a relay with no controller
// registered has no entry in POST /controllers/list, so the app never learns
// its RelayID and cannot backfill the link for it. Such a phone gets linked on
// its next pairing with that relay; until then, removing it there leaves its
// household entry in place, and it shows up as an extra row in the app's
// Paired devices list that an owner can remove.
//
// The id is self-asserted by the phone, so the cloud must treat it as a label
// scoped to the caller's own household and relay — never as proof of anything,
// and never as a way to reach another bearer's link.
type AppBearerRelayDeviceRequest struct {
	RelayID       string `json:"relay_id"`
	RelayDeviceID string `json:"relay_device_id"`
}

// ---- Subscription claim (self-service, docs/rc-claim-app-contract.md) ----
//
// The last rung of the recovery ladder app-bearer-contract.md §6 cannot
// reach: a customer whose relay is physically gone, and whose subscription a
// RevenueCat TRANSFER re-pointed at a ghost household before the customer's
// own fresh install ever minted. The deployed cloud once served three routes
// here; Option A's "decision (b)" removed the poll/objection surface (GET
// /rc-claim/{claim_id} and POST /rc-claim/{claim_id}/object), so only POST
// /rc-claim survives — sharing no resolver kind with the household routes
// above, since the claimant who opens a claim has no household and no
// bearer, which is the whole reason the flow exists. The
// RcClaimStatusResponse and RcClaimObjectRequest shapes that served the two
// retired routes are gone from this package too, matching the app-canonical
// fixture (shared/test-fixtures/relay-wire-parity.json) as of pool-apps#622.

// RcClaimInitRequest is POST /rc-claim (public mux, attestation-gated,
// BEARER-LESS — contract §2). AppUserID is the RevenueCat id the caller
// holds in the store; it is the value under claim, and it never selects the
// caller's OWN household, because the caller has none.
//
// The iOS bootstrap fields mirror AppBearerMintRequest's exactly (both
// together or neither), with one deliberate difference: the clientDataHash
// preimage is attestClientData(challenge, "") — AppUserID is NOT folded in,
// matching the five /push-sources routes' bootstrap rather than the mint's.
// The claim gains little from id-binding the attestation — the possession
// control is the store_proof (see StoreProof's doc) — a store-issued
// credential the server validates, carried in this request's body — not the
// pre-Option-A objection window this route used to rely on (see the section
// header) — and one fewer preimage variant is one fewer way for the app to
// compute the wrong hash (contract §2 states the preimage normatively). The
// preimage stays attestClientData(challenge, "") across both.
type RcClaimInitRequest struct {
	AppUserID string `json:"app_user_id"`
	// Platform is audit-only ("ios" | "android"), as at mint.
	Platform string `json:"platform,omitempty"`
	// AttestChallenge — see DeviceRegisterRequest.AttestChallenge's doc.
	AttestChallenge string `json:"attest_challenge,omitempty"`
	// AttestKeyID + Attestation — the iOS bootstrap. A claimant is typically a
	// fresh install with no registered App Attest key and no bearer to
	// register one through, exactly like the five /push-sources routes.
	AttestKeyID string `json:"attest_key_id,omitempty"`
	Attestation string `json:"attestation,omitempty"`
	// StoreProof — see StoreProof's doc. A claim that releases a store-backed
	// id is a bind (the follow-up mint re-binds it), so it is gated by the
	// same predicate as the founding mint.
	StoreProof *StoreProof `json:"store_proof,omitempty"`
}

// RcClaimInitResponse is POST /rc-claim's response body: ONE wire shape across the
// branches contract §2 defines, keyed on Status.
//
// The deployed cloud answers "free", "holder_active", or "released" — Option
// A's store proof-of-possession release decides the outcome INSTANTLY, with
// no pending state: a release happens at most once per id, so there is
// nothing left to poll for and nothing left to object to, which is why the
// poll/object routes and shapes retired (see the section header above). The
// pre-Option-A "pending" branch, its repeat-init idempotency contract, and
// the claim/objection window it drove are gone with it. ClaimID and ExpiresAt
// were kept in the shape only for the deployed-cloud compatibility window;
// that window is now closed (the cloud runs Option A and never populates
// them), so both fields are dropped here too.
type RcClaimInitResponse struct {
	Status string `json:"status"` // "free" | "holder_active" | "released"
}

// ---- Agent self-update (LAN API /v1/update) ----

// UpdateAdvisory means the running version has a known security issue, fixed in
// FixedIn. Informational only — it never triggers an install; a relay whose
// owner disabled auto-update is escalated to (the app nags it), never
// overridden (design doc §2.5). This is the app-facing wire shape surfaced
// through GET /v1/update; the control plane's own advisory type lives in
// internal/agent/cloud and is mapped onto this on the way out.
type UpdateAdvisory struct {
	Severity string `json:"severity"` // "security" today; treat unknown as security
	Message  string `json:"message"`  // short, owner-readable, display as-is
	FixedIn  string `json:"fixed_in"` // the version that resolves it; always > current
}

// UpdateResult is the outcome of the last update attempt, produced by the
// privileged updater helper and surfaced verbatim through GET /v1/update.
type UpdateResult struct {
	Status     string `json:"status"` // "ok" | "rolled_back" | "rejected"
	From       string `json:"from,omitempty"`
	To         string `json:"to,omitempty"`
	Error      string `json:"error,omitempty"`       // diagnostic on non-ok, not for display
	FinishedAt string `json:"finished_at,omitempty"` // RFC 3339
}

// UpdateStatusResponse is GET /v1/update — and the body of every other
// /v1/update response. It is cached state, no network I/O. After a 202 from
// POST /v1/update/apply the agent restarts: clients should expect a short
// disconnect and poll GET /v1/info until version changes (a rollback returns it
// to the OLD value, with LastResult.Status = "rolled_back"). Treat every field
// except Current, Auto and InProgress as optional — decode defensively.
type UpdateStatusResponse struct {
	Current    string          `json:"current"`
	Available  string          `json:"available,omitempty"` // omitted when up to date — presence IS the "update available" signal
	Auto       bool            `json:"auto"`
	InProgress bool            `json:"in_progress"`
	LastCheck  string          `json:"last_check,omitempty"`  // RFC 3339
	CheckError string          `json:"check_error,omitempty"` // "cloud_unreachable" — informational, never an HTTP error
	Advisory   *UpdateAdvisory `json:"advisory,omitempty"`
	LastResult *UpdateResult   `json:"last_result,omitempty"`
}

// UpdateSettingsRequest is PUT /v1/update — the auto-update toggle, and the
// whole opt-out mechanism. Auto is a pointer so an absent field is a 400
// bad_json rather than silently meaning false.
type UpdateSettingsRequest struct {
	Auto *bool `json:"auto"`
}

// PollIntervalResponse is GET /v1/poll-interval and the 200 body of
// PUT and DELETE /v1/poll-interval (both legs; poolpilot-relay#68). GET is
// open to any paired device; PUT and DELETE are owner-only, and a member
// device gets 403 {"error":"owner_required"}. DELETE clears the override, so
// the relay falls back to DefaultSeconds (POLL_INTERVAL) again.
//
//   - Seconds is the EFFECTIVE cadence the poller runs at right now: the
//     persisted override when one is set, else DefaultSeconds.
//   - DefaultSeconds is what the relay falls back to without an override —
//     POLL_INTERVAL from the env file, else 60. It may lie OUTSIDE
//     MinSeconds..MaxSeconds (an operator or e2e value such as 1 s).
//   - Overridden reports whether an override from PUT is in force.
//   - MinSeconds/MaxSeconds are the bounds PUT accepts (3..600), so clients
//     never hard-code them.
type PollIntervalResponse struct {
	Seconds        int  `json:"seconds"`
	DefaultSeconds int  `json:"default_seconds"`
	Overridden     bool `json:"overridden"`
	MinSeconds     int  `json:"min_seconds"`
	MaxSeconds     int  `json:"max_seconds"`
}

// PollIntervalRequest is PUT /v1/poll-interval: set the controller poll
// cadence in whole seconds, MinSeconds..MaxSeconds inclusive. It is persisted
// in the relay's state, takes precedence over POLL_INTERVAL, survives restarts
// and is applied live (the next poll is one new interval after the change).
// Seconds is a pointer so an absent field is a 400 bad_json rather than
// silently meaning 0. An out-of-range value is a 400
// {"error":"poll_interval_out_of_range","min_seconds":3,"max_seconds":600}.
type PollIntervalRequest struct {
	Seconds *int `json:"seconds"`
}

// ---- Relay lifecycle (cloud POST /relay/status, relay-bearer) ----

// RelayStatusResponse is the 200 body of the control plane's POST /relay/status
// (poolpilot-cloud#242; contract: poolpilot-cloud docs/relay-lifecycle-contract.md).
// The agent asks it, bodyless, with its frpc token as the bearer, when its
// tunnel cannot log in, and while it has parked the tunnel. frp has no
// server→client message, so this is the only way the agent learns WHY frps
// keeps refusing it.
//
// State is one of the RelayState* constants. A value this agent does not
// recognise reads as "no signal" (the agent changes nothing), so a newer
// control plane may add states without breaking older agents. Reason is
// machine-readable detail (RelayReason*), informational only: no agent
// decision may depend on it beyond logging, the parked-tunnel status text, and
// holding device removal reports while "revoked" (DevicePushRevokeRequest).
//
// Only a 200 carrying this body is a signal. A 401 means the control plane
// knows neither the token nor a tombstone for it — never destructive on its
// own; every other status (404/405 from a control plane older than the route,
// 429 throttle, 5xx, transport errors) is "no signal".
type RelayStatusResponse struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// RelayState* are RelayStatusResponse.State values.
const (
	// RelayStateActive: the relay is known and its household entitled — the
	// tunnel may run.
	RelayStateActive = "active"
	// RelayStateSuspended: the relay is known but its household is not entitled
	// (lapsed, free, or admin-revoked — the latter is reversible via the
	// operator's reactivate). The agent parks its tunnel and KEEPS its
	// credentials, resuming when the answer turns active again.
	RelayStateSuspended = "suspended"
	// RelayStateDeleted: the relay's household was erased
	// (RelayReasonHouseholdDeleted), or the cloud's janitor deleted the
	// released relay's row (RelayReasonRelayDeleted); either way the cloud
	// holds a tombstone for this token. The agent drops all household data and
	// returns to the setup-ready state, keeping its own identity (agent id +
	// TLS key, so the pairing fingerprint stays valid).
	RelayStateDeleted = "deleted"
)

// RelayReason* are RelayStatusResponse.Reason values.
const (
	RelayReasonLapsed           = "lapsed"
	RelayReasonFree             = "free"
	RelayReasonRevoked          = "revoked"
	RelayReasonHouseholdDeleted = "household_deleted"
	// RelayReasonRelayDeleted: the cloud's janitor deleted this relay's row
	// after the relay was released (poolpilot-cloud
	// docs/relay-lifecycle-contract.md §3); unlike RelayReasonHouseholdDeleted,
	// the household may still exist. Same agent behaviour as
	// RelayReasonHouseholdDeleted: the agent acts on State, which is
	// RelayStateDeleted for both.
	RelayReasonRelayDeleted = "relay_deleted"
)
