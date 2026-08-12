package app

import (
	"crypto/tls"
	"log/slog"
	"time"

	"github.com/target/goalert/config"
	"github.com/target/goalert/expflag"
	"github.com/target/goalert/keyring"
	"github.com/target/goalert/swo"
	"github.com/target/goalert/util/log"
)

type Config struct {
	LegacyLogger *log.Logger

	Logger *slog.Logger

	ExpFlags expflag.FlagSet

	ListenAddr  string
	Verbose     bool
	JSON        bool
	LogRequests bool
	APIOnly     bool
	LogEngine   bool

	ForceRiverDBTime bool

	PublicURL string

	TLSListenAddr string
	TLSConfig     *tls.Config

	SysAPIListenAddr string
	SysAPICertFile   string
	SysAPIKeyFile    string
	SysAPICAFile     string

	SMTPListenAddr        string
	SMTPListenAddrTLS     string
	SMTPMaxRecipients     int
	TLSConfigSMTP         *tls.Config
	SMTPAdditionalDomains string

	EmailIntegrationDomain string

	HTTPPrefix string

	DBMaxOpen int
	DBMaxIdle int

	MaxReqBodyBytes   int64
	MaxReqHeaderBytes int

	DisableHTTPSRedirect bool

	EnableSecureHeaders bool

	TwilioBaseURL string
	SlackBaseURL  string

	DBURL     string
	DBURLNext string

	StatusAddr string

	EngineCycleTime time.Duration

	EncryptionKeys keyring.Keys

	RegionName string

	StubNotifiers bool

	UIDir string

	// InitialConfig will be pushed into the config store
	// if specified before the engine is started.
	InitialConfig *config.Config

	// SlackOverrides, if non-nil, contains Slack settings sourced from CLI
	// flags or environment variables that should be merged into the config
	// store on startup. Only fields explicitly set (i.e. non-nil) are applied.
	SlackOverrides *SlackOverrides

	// SWO should be set to operate in switchover mode.
	SWO *swo.Manager
}

// SlackOverrides holds Slack credential / feature-flag overrides supplied at
// process startup (CLI / env). Each field is a pointer so callers can express
// "leave the existing value alone" by leaving the field nil.
type SlackOverrides struct {
	Enable              *bool
	InteractiveMessages *bool
	ClientID            *string
	ClientSecret        *string
	AccessToken         *string
	SigningSecret       *string
}
