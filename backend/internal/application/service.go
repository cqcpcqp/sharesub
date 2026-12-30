package application

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/sharesub/sharesub/backend/internal/domain"
	"github.com/sharesub/sharesub/backend/internal/payment"
	"github.com/sharesub/sharesub/backend/internal/security"
)

const oauthFlowTTL = 15 * time.Minute
const MaxAvatarBytes = 2 << 20
const defaultEmailVerificationTTL = time.Hour
const defaultEmailResendCooldown = time.Minute

type Service struct {
	codexState           *CodexStateService
	logger               *slog.Logger
	pricingCache         sync.Map
	paymentConfig        payment.Config
	store                Store
	security             *security.Manager
	oauth                OpenAIOAuth
	quotaProber          QuotaProber
	sessionTTL           time.Duration
	redirectURI          string
	publicURL            string
	now                  func() time.Time
	traffic              *accountTrafficController
	concurrencyFlush     sync.Mutex
	runtimeStatus        RuntimeStatusProvider
	emailSender          EmailVerificationSender
	emailVerificationTTL time.Duration
	emailResendCooldown  time.Duration
	planCreationEnabled  *bool
}

type RuntimeStatusProvider interface {
	Snapshot(context.Context) domain.AdminRuntimeStatus
}

type EmailVerificationSender interface {
	SendEmailVerification(context.Context, string, string) error
}

type AuthResult struct {
	User  domain.User `json:"user"`
	Token string      `json:"token"`
}

type OAuthStart struct {
	AuthorizationURL string `json:"authorization_url"`
	FlowID           string `json:"flow_id"`
}

type CreatedInvite struct {
	Invite    domain.Invite `json:"invite"`
	InviteURL string        `json:"invite_url"`
}

type CreatedAPIKey struct {
	APIKey domain.APIKey `json:"api_key"`
	Key    string        `json:"key"`
}

type AccountConfigInput struct {
	Name                 string                  `json:"name"`
	Notes                string                  `json:"notes"`
	ProxyURL             string                  `json:"proxy_url"`
	MaxConcurrency       int                     `json:"max_concurrency"`
	RPMLimit             int                     `json:"rpm_limit"`
	FastPolicy           []domain.FastPolicyRule `json:"fast_policy"`
	CodexFingerprintMode string                  `json:"codex_fingerprint_mode"`
	StateEnabled         bool                    `json:"state_enabled"`
	RequestTimezone      string                  `json:"request_timezone"`
	Status               string                  `json:"status"`
}

func NewService(store Store, securityManager *security.Manager, oauth OpenAIOAuth, sessionTTL time.Duration, redirectURI, publicURL string, quotaProber ...QuotaProber) *Service {
	service := &Service{store: store, security: securityManager, oauth: oauth, sessionTTL: sessionTTL, redirectURI: redirectURI, publicURL: strings.TrimRight(publicURL, "/"), now: time.Now, traffic: newAccountTrafficController(), emailVerificationTTL: defaultEmailVerificationTTL, emailResendCooldown: defaultEmailResendCooldown}
	service.traffic.now = func() time.Time { return service.now() }
	if len(quotaProber) > 0 {
		service.quotaProber = quotaProber[0]
	}
	return service
}

func NewServiceWithEmailVerification(store Store, securityManager *security.Manager, oauth OpenAIOAuth, sessionTTL time.Duration, redirectURI, publicURL string, emailSender EmailVerificationSender, verificationTTL, resendCooldown time.Duration, quotaProber ...QuotaProber) *Service {
	service := NewService(store, securityManager, oauth, sessionTTL, redirectURI, publicURL, quotaProber...)
	service.emailSender = emailSender
	service.emailVerificationTTL = verificationTTL
	service.emailResendCooldown = resendCooldown
	return service
}

func (s *Service) SetRuntimeStatusProvider(provider RuntimeStatusProvider) {
	s.runtimeStatus = provider
}

func (s *Service) SetPlanCreationEnabled(enabled bool) {
	s.planCreationEnabled = &enabled
}

func (s *Service) planCreationAllowed() bool {
	return s.planCreationEnabled == nil || *s.planCreationEnabled
}

func (s *Service) decorateUser(user domain.User) domain.User {
	user.IsAdmin = user.Role == domain.RoleAdmin
	return user
}

// SetLogger configures application diagnostics during startup.
func (s *Service) SetLogger(logger *slog.Logger) { s.logger = logger }
