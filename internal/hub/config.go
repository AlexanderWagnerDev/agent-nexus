package hub

// Config is the hub runtime configuration.
type Config struct {
	Addr      string
	DataDir   string
	PublicURL string
	TLSCert   string
	TLSKey    string
	HubName   string
	// MetricsEnabled exposes /metrics. MetricsToken is the required bearer
	// token; an empty token disables the endpoint even when enabled is true.
	MetricsEnabled bool
	MetricsToken   string
	// Concurrency limits for new runs. Zero disables the corresponding check.
	MaxRunsPerHost    int
	MaxRunsPerUser    int
	MaxRunsPerProject int
	// RequireSignedCommands rejects prompt/approval/stop writes unless the
	// browser or native client signs them with a registered device key.
	RequireSignedCommands bool
	// SetupToken, when set, must be supplied to POST /api/v1/setup. A public
	// first-run deployment otherwise lets the first caller become owner.
	SetupToken string
	// TrustedProxies lists IPs and CIDRs whose X-Forwarded-For header is
	// honoured. Loopback is always trusted; private peers are not implicit.
	TrustedProxies []string
}

type ctxKey int

const (
	ctxUser ctxKey = iota
	ctxDevice
	ctxToken
	ctxStepUp
	ctxRequestID
)
