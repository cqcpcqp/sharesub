package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sharesub/sharesub/backend/internal/domain"
	"github.com/sharesub/sharesub/backend/migrations"
)

func TestMigrationAndPublicPlanWorkflow(t *testing.T) {
	databaseURL := os.Getenv("SHARESUB_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("SHARESUB_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	schema := fmt.Sprintf("sharesub_test_%d", time.Now().UnixNano())
	identifier := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	}()

	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	store := &Store{pool: pool}

	initial, err := migrations.Files.ReadFile("001_initial.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(initial)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		CREATE TABLE schema_migrations (name TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now());
		-- Temporarily mark 024 applied so the first migration pass stops at the
		-- schema that existed immediately before this migration.
		INSERT INTO schema_migrations(name) VALUES
			('001_initial.sql'),
			('024_plan_account_quota_baselines.sql'),
			('025_repair_legacy_plan_quota_baselines.sql')`); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	audit := func(id, actor, resourceID string) domain.AuditEvent {
		return domain.AuditEvent{ID: id, ActorUserID: actor, Action: id, ResourceType: "plan", ResourceID: resourceID, Metadata: json.RawMessage(`{}`), CreatedAt: now}
	}
	batch := &pgx.Batch{}
	batch.Queue(`INSERT INTO users(id,email,password_hash,status,created_at,updated_at) VALUES('owner','owner@example.com','hash','active',$1,$1)`, now)
	batch.Queue(`INSERT INTO openai_accounts(id,owner_user_id,email,chatgpt_account_id,plan_type,access_token_ciphertext,refresh_token_ciphertext,token_expires_at,status,created_at,updated_at) VALUES('account','owner','openai@example.com','chatgpt-account','plus',$2,$3,$4,'active',$1,$1)`, now, []byte("access"), []byte("refresh"), now.Add(time.Hour))
	batch.Queue(`INSERT INTO openai_accounts(id,owner_user_id,email,chatgpt_account_id,plan_type,access_token_ciphertext,refresh_token_ciphertext,token_expires_at,status,created_at,updated_at) VALUES('account-without-snapshot','owner','no-snapshot@example.com','no-snapshot-chatgpt','plus',$2,$3,$4,'active',$1,$1)`, now, []byte("access"), []byte("refresh"), now.Add(time.Hour))
	batch.Queue(`INSERT INTO shared_plans(id,owner_user_id,account_id,name,status,created_at,updated_at) VALUES('plan','owner','account','公开测试','active',$1,$1)`, now)
	batch.Queue(`INSERT INTO shared_plans(id,owner_user_id,account_id,name,status,created_at,updated_at) VALUES('plan-without-snapshot','owner','account-without-snapshot','无快照测试','active',$1,$1)`, now)
	batch.Queue(`INSERT INTO plan_members(id,plan_id,user_id,role,status,share_basis_points,created_at,updated_at) VALUES('owner-member','plan','owner','owner','active',6000,$1,$1)`, now)
	batch.Queue(`INSERT INTO plan_members(id,plan_id,user_id,role,status,share_basis_points,created_at,updated_at) VALUES('owner-no-snapshot-member','plan-without-snapshot','owner','owner','active',6000,$1,$1)`, now)
	batch.Queue(`INSERT INTO member_api_keys(id,member_id,user_id,name,key_prefix,key_hash,status,created_at) VALUES('legacy-key','owner-member','owner','旧 Key','sk-sharesub-old',$2,'active',$1)`, now, []byte("hash"))
	batch.Queue(`INSERT INTO member_api_keys(id,member_id,user_id,name,key_prefix,key_hash,status,created_at) VALUES('legacy-no-snapshot-key','owner-no-snapshot-member','owner','无快照 Key','sk-sharesub-no-snapshot',$2,'active',$1)`, now, []byte("no-snapshot-hash"))
	batch.Queue(`INSERT INTO account_quota_snapshots(account_id,window_type,window_start,reset_at,used_micros,updated_at) VALUES('account','5h',$1,$2,40000000,$1)`, now.Add(-time.Hour), now.Add(4*time.Hour))
	batch.Queue(`INSERT INTO account_quota_snapshots(account_id,window_type,window_start,reset_at,used_micros,updated_at) VALUES('account','7d',$1,$2,82000000,$1)`, now.Add(-24*time.Hour), now.Add(6*24*time.Hour))
	if err := pool.SendBatch(ctx, batch).Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate legacy schema through 022: %v", err)
	}
	var migratedUSDLimit *int64
	if err := pool.QueryRow(ctx, `SELECT usd_limit_micros FROM plan_members WHERE id='owner-member'`).Scan(&migratedUSDLimit); err != nil || migratedUSDLimit != nil {
		t.Fatalf("existing member must default to unlimited: %v, %v", migratedUSDLimit, err)
	}
	if _, err := pool.Exec(ctx, `
		DELETE FROM schema_migrations WHERE name IN (
			'024_plan_account_quota_baselines.sql',
			'025_repair_legacy_plan_quota_baselines.sql'
		);
		CREATE INDEX quota_usage_events_account_window_created_idx
			ON quota_usage_events(account_id,window_type,window_start,created_at,id);
		INSERT INTO schema_migrations(name) VALUES('023_member_quota_baseline_lookup.sql')`); err != nil {
		t.Fatal(err)
	}
	legacyBatch := &pgx.Batch{}
	legacyBatch.Queue(`INSERT INTO gateway_request_metrics(
		request_id,api_key_id,plan_id,account_id,member_id,status_code,ttft_ms,duration_ms,estimated_cost_micros,created_at
	) VALUES('legacy-binding-request','legacy-key','plan','account','owner-member',200,0,1,100,$1)`, now.Add(-30*time.Minute))
	legacyBatch.Queue(`INSERT INTO gateway_metric_daily_rollups(
		usage_day,user_id,plan_id,account_id,member_id,request_count,success_count,
		input_tokens,output_tokens,cached_tokens,estimated_cost_micros
	) VALUES($1,'owner','plan','account','owner-member',1,1,10,5,0,25)`, now.UTC().Truncate(24*time.Hour))
	if err := pool.SendBatch(ctx, legacyBatch).Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
	var migrationCount int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations WHERE name='024_plan_account_quota_baselines.sql'`).Scan(&migrationCount); err != nil || migrationCount != 1 {
		t.Fatalf("024 migration registrations = %d, error = %v", migrationCount, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations WHERE name='025_repair_legacy_plan_quota_baselines.sql'`).Scan(&migrationCount); err != nil || migrationCount != 1 {
		t.Fatalf("025 migration registrations = %d, error = %v", migrationCount, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations WHERE name='026_authoritative_quota_snapshots.sql'`).Scan(&migrationCount); err != nil || migrationCount != 1 {
		t.Fatalf("026 migration registrations = %d, error = %v", migrationCount, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations WHERE name='027_email_verification.sql'`).Scan(&migrationCount); err != nil || migrationCount != 1 {
		t.Fatalf("027 migration registrations = %d, error = %v", migrationCount, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations WHERE name='028_quota_reset_votes.sql'`).Scan(&migrationCount); err != nil || migrationCount != 1 {
		t.Fatalf("028 migration registrations = %d, error = %v", migrationCount, err)
	}
	var legacySnapshotAuthoritative bool
	var legacySnapshotAuthoritativeAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT authoritative,authoritative_at FROM account_quota_snapshots WHERE account_id='account' AND window_type='7d'`).Scan(&legacySnapshotAuthoritative, &legacySnapshotAuthoritativeAt); err != nil {
		t.Fatal(err)
	}
	if legacySnapshotAuthoritative || legacySnapshotAuthoritativeAt != nil {
		t.Fatalf("legacy snapshot authority = %v at %v, want unclassified", legacySnapshotAuthoritative, legacySnapshotAuthoritativeAt)
	}
	for _, obsoleteTable := range []string{"member_quota_windows", "quota_usage_events"} {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, obsoleteTable).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Fatalf("obsolete quota attribution table %s still exists", obsoleteTable)
		}
	}
	var obsoleteIndexExists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('quota_usage_events_account_window_created_idx') IS NOT NULL`).Scan(&obsoleteIndexExists); err != nil {
		t.Fatal(err)
	}
	if obsoleteIndexExists {
		t.Fatal("obsolete 023 quota attribution index still exists")
	}
	var legacyMetricGeneration, legacyRollupGeneration int64
	if err := pool.QueryRow(ctx, `SELECT account_binding_generation FROM gateway_request_metrics WHERE request_id='legacy-binding-request'`).Scan(&legacyMetricGeneration); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT account_binding_generation FROM gateway_metric_daily_rollups WHERE plan_id='plan'`).Scan(&legacyRollupGeneration); err != nil {
		t.Fatal(err)
	}
	if legacyMetricGeneration != 0 || legacyRollupGeneration != 0 {
		t.Fatalf("legacy accounting generations = metric %d, rollup %d", legacyMetricGeneration, legacyRollupGeneration)
	}
	if err := store.RecordGatewayMetric(ctx, domain.GatewayMetric{
		RequestID: "legacy-binding-request", APIKeyID: "legacy-key", PlanID: "plan", AccountID: "account",
		MemberID: "owner-member", AccountBindingGeneration: 1, Model: "gpt-5.6-sol",
		RequestedModel: "gpt-5.6-sol", UpstreamModel: "gpt-5.6-sol", BillingModel: "gpt-5.6-sol",
		StatusCode: http.StatusOK, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordGatewayMetric(ctx, domain.GatewayMetric{
		RequestID: "legacy-binding-request", APIKeyID: "legacy-key", PlanID: "plan-without-snapshot", AccountID: "account",
		MemberID: "owner-no-snapshot-member", AccountBindingGeneration: 0, Model: "gpt-5.6-sol",
		RequestedModel: "gpt-5.6-sol", UpstreamModel: "gpt-5.6-sol", BillingModel: "gpt-5.6-sol",
		StatusCode: http.StatusOK, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	var bindingMetricCount int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM gateway_request_metrics WHERE request_id='legacy-binding-request'`).Scan(&bindingMetricCount); err != nil || bindingMetricCount != 3 {
		t.Fatalf("same request across binding generations = %d, error = %v", bindingMetricCount, err)
	}
	var legacyGeneration int64
	var boundAt time.Time
	if err := pool.QueryRow(ctx, `SELECT account_binding_generation,account_bound_at FROM shared_plans WHERE id='plan'`).Scan(&legacyGeneration, &boundAt); err != nil {
		t.Fatal(err)
	}
	if legacyGeneration != 0 || boundAt.IsZero() {
		t.Fatalf("legacy Plan binding = generation %d, bound at %s", legacyGeneration, boundAt)
	}
	rows, err := pool.Query(ctx, `SELECT window_type,baseline_used_micros,accounting_started_at FROM plan_account_quota_baselines WHERE plan_id='plan' ORDER BY window_type`)
	if err != nil {
		t.Fatal(err)
	}
	legacyBaselines := make(map[string]int64)
	var baselineStartedAt time.Time
	for rows.Next() {
		var windowType string
		var baseline int64
		if err := rows.Scan(&windowType, &baseline, &baselineStartedAt); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		legacyBaselines[windowType] = baseline
		var wantAccountingStartedAt time.Time
		switch windowType {
		case domain.Window5H:
			wantAccountingStartedAt = now.Add(-time.Hour)
		case domain.Window7D:
			wantAccountingStartedAt = now.Add(-24 * time.Hour)
		}
		if !baselineStartedAt.Equal(wantAccountingStartedAt) {
			rows.Close()
			t.Fatalf("legacy %s accounting started at %s, want existing window start %s", windowType, baselineStartedAt, wantAccountingStartedAt)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	if legacyBaselines[domain.Window5H] != 0 || legacyBaselines[domain.Window7D] != 0 || len(legacyBaselines) != 2 {
		t.Fatalf("legacy Plan baselines = %+v", legacyBaselines)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE plan_account_quota_baselines b
		SET baseline_used_micros=q.used_micros,accounting_started_at=$1
		FROM account_quota_snapshots q
		WHERE b.plan_id='plan' AND q.account_id=b.account_id AND q.window_type=b.window_type`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM schema_migrations WHERE name='025_repair_legacy_plan_quota_baselines.sql'`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("repair legacy baselines after original 024: %v", err)
	}
	var repairedBaseline int64
	var repairedAccountingStartedAt time.Time
	if err := pool.QueryRow(ctx, `SELECT baseline_used_micros,accounting_started_at FROM plan_account_quota_baselines WHERE plan_id='plan' AND window_type='7d'`).Scan(&repairedBaseline, &repairedAccountingStartedAt); err != nil {
		t.Fatal(err)
	}
	if repairedBaseline != 0 || !repairedAccountingStartedAt.Equal(now.Add(-24*time.Hour)) {
		t.Fatalf("repaired legacy 7d baseline = %d, accounting started at %s", repairedBaseline, repairedAccountingStartedAt)
	}
	legacyRoutes, err := store.ResolveGatewayRoutes(ctx, []byte("hash"), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(legacyRoutes.Candidates) != 1 || legacyRoutes.Candidates[0].UsageMicros != 82_000_000 || legacyRoutes.Candidates[0].AccountUsageMicros != 82_000_000 {
		t.Fatalf("legacy Plan usage after migration = %+v", legacyRoutes.Candidates)
	}
	var noSnapshotBaselineCount int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM plan_account_quota_baselines WHERE plan_id='plan-without-snapshot'`).Scan(&noSnapshotBaselineCount); err != nil || noSnapshotBaselineCount != 0 {
		t.Fatalf("baseline rows for legacy Plan without snapshots = %d, error = %v", noSnapshotBaselineCount, err)
	}
	noSnapshotRoutes, err := store.ResolveGatewayRoutes(ctx, []byte("no-snapshot-hash"), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(noSnapshotRoutes.Candidates) != 1 || noSnapshotRoutes.Candidates[0].Plan.ID != "plan-without-snapshot" || noSnapshotRoutes.Candidates[0].UsageMicros != 0 || noSnapshotRoutes.Candidates[0].AccountUsageMicros != 0 {
		t.Fatalf("legacy Plan without snapshots routes = %+v", noSnapshotRoutes.Candidates)
	}
	firstObservedAt := now.Add(time.Minute)
	if err := store.RecordAccountQuotaSignals(ctx, "plan-without-snapshot", "account-without-snapshot", 0, []domain.QuotaSignal{
		{WindowType: domain.Window5H, WindowStart: now, ResetAt: now.Add(5 * time.Hour), AccountUsedMicros: 35_000_000},
		{WindowType: domain.Window7D, WindowStart: now.Add(-24 * time.Hour), ResetAt: now.Add(6 * 24 * time.Hour), AccountUsedMicros: 45_000_000},
	}, firstObservedAt); err != nil {
		t.Fatal(err)
	}
	rows, err = pool.Query(ctx, `SELECT window_type,baseline_used_micros,accounting_started_at FROM plan_account_quota_baselines WHERE plan_id='plan-without-snapshot'`)
	if err != nil {
		t.Fatal(err)
	}
	firstObservedBaselines := make(map[string]int64)
	for rows.Next() {
		var windowType string
		var baseline int64
		var accountingStartedAt time.Time
		if err := rows.Scan(&windowType, &baseline, &accountingStartedAt); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if !accountingStartedAt.Equal(firstObservedAt) {
			rows.Close()
			t.Fatalf("first-observed baseline started at %s, want %s", accountingStartedAt, firstObservedAt)
		}
		firstObservedBaselines[windowType] = baseline
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	if firstObservedBaselines[domain.Window5H] != 35_000_000 || firstObservedBaselines[domain.Window7D] != 45_000_000 || len(firstObservedBaselines) != 2 {
		t.Fatalf("first-observed legacy baselines = %+v", firstObservedBaselines)
	}
	if _, err := pool.Exec(ctx, `
		DELETE FROM gateway_request_metrics WHERE request_id='legacy-binding-request';
		DELETE FROM gateway_metric_daily_rollups WHERE plan_id='plan';
		DELETE FROM shared_plans WHERE id='plan-without-snapshot';
		DELETE FROM openai_accounts WHERE id='account-without-snapshot'`); err != nil {
		t.Fatal(err)
	}
	subscriptionExpiresAt := now.Add(30 * 24 * time.Hour)
	if _, err := pool.Exec(ctx, `UPDATE openai_accounts SET subscription_expires_at=$1 WHERE id='account'`, subscriptionExpiresAt); err != nil {
		t.Fatal(err)
	}

	var username, migratedPlanID, allocationMode string
	if err := pool.QueryRow(ctx, `SELECT username FROM users WHERE id='owner'`).Scan(&username); err != nil {
		t.Fatal(err)
	}
	if username == "" {
		t.Fatal("migration did not assign a username")
	}
	registered := domain.User{ID: "registered", Username: "registered", Email: "registered@example.com", PasswordHash: "hash", Status: domain.StatusActive, Role: domain.RoleUser, CreatedAt: now}
	acceptance := domain.AgreementAcceptance{UserID: registered.ID, TermsVersion: "2026-08-05", PrivacyPolicyVersion: "2026-08-05", AcceptableUseVersion: "2026-08-05", AcceptedAt: now}
	if err := store.CreateUserWithAgreement(ctx, registered, acceptance); err != nil {
		t.Fatal(err)
	}
	var acceptedAt time.Time
	if err := pool.QueryRow(ctx, `SELECT accepted_at FROM user_agreement_acceptances WHERE user_id=$1 AND terms_version=$2 AND privacy_policy_version=$3 AND acceptable_use_version=$4`, registered.ID, acceptance.TermsVersion, acceptance.PrivacyPolicyVersion, acceptance.AcceptableUseVersion).Scan(&acceptedAt); err != nil {
		t.Fatal(err)
	}
	if !acceptedAt.Equal(now) {
		t.Fatalf("agreement accepted_at = %s, want %s", acceptedAt, now)
	}
	verificationUser := domain.User{ID: "verification-user", Username: "verification-user", Email: "verification@example.com", PasswordHash: "hash", Status: domain.StatusActive, Role: domain.RoleUser, CreatedAt: now}
	verificationAcceptance := domain.AgreementAcceptance{UserID: verificationUser.ID, TermsVersion: "2026-08-05", PrivacyPolicyVersion: "2026-08-17", AcceptableUseVersion: "2026-08-05", AcceptedAt: now}
	verification := domain.EmailVerificationToken{ID: "verification-1", UserID: verificationUser.ID, TokenHash: []byte("verification-hash-1"), ExpiresAt: now.Add(time.Hour), CreatedAt: now}
	if err := store.CreateUserWithEmailVerification(ctx, verificationUser, verificationAcceptance, verification); err != nil {
		t.Fatal(err)
	}
	storedVerificationUser, err := store.UserByEmail(ctx, verificationUser.Email)
	if err != nil || storedVerificationUser.EmailVerifiedAt != nil {
		t.Fatalf("new verification user = %+v, error = %v", storedVerificationUser, err)
	}
	tooSoon := domain.EmailVerificationToken{ID: "verification-too-soon", UserID: verificationUser.ID, TokenHash: []byte("verification-hash-too-soon"), ExpiresAt: now.Add(time.Hour), CreatedAt: now.Add(30 * time.Second)}
	if err := store.CreateEmailVerificationToken(ctx, tooSoon, time.Minute, time.Hour, 5); !errors.Is(err, domain.ErrEmailResendTooSoon) {
		t.Fatalf("too-soon resend error = %v", err)
	}
	unsentVerification := domain.EmailVerificationToken{ID: "verification-unsent", UserID: verificationUser.ID, TokenHash: []byte("verification-hash-unsent"), ExpiresAt: now.Add(61*time.Second + time.Hour), CreatedAt: now.Add(61 * time.Second)}
	if err := store.CreateEmailVerificationToken(ctx, unsentVerification, time.Minute, time.Hour, 5); err != nil {
		t.Fatalf("create unsent verification token: %v", err)
	}
	if err := store.DeleteEmailVerificationToken(ctx, unsentVerification.ID, verificationUser.ID); err != nil {
		t.Fatalf("delete unsent verification token: %v", err)
	}
	var originalConsumedAt *time.Time
	var unsentTokenExists bool
	if err := pool.QueryRow(ctx, `SELECT consumed_at FROM email_verification_tokens WHERE id=$1`, verification.ID).Scan(&originalConsumedAt); err != nil || originalConsumedAt != nil {
		t.Fatalf("original verification remains active = %v, %v", originalConsumedAt, err)
	}
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM email_verification_tokens WHERE id=$1)`, unsentVerification.ID).Scan(&unsentTokenExists); err != nil || unsentTokenExists {
		t.Fatalf("unsent verification deleted = %v, %v", unsentTokenExists, err)
	}
	latestVerification := verification
	for index := 2; index <= 5; index++ {
		createdAt := now.Add(time.Duration(index-1) * 61 * time.Second)
		latestVerification = domain.EmailVerificationToken{
			ID: fmt.Sprintf("verification-%d", index), UserID: verificationUser.ID,
			TokenHash: []byte(fmt.Sprintf("verification-hash-%d", index)), ExpiresAt: createdAt.Add(time.Hour), CreatedAt: createdAt,
		}
		if err := store.CreateEmailVerificationToken(ctx, latestVerification, time.Minute, time.Hour, 5); err != nil {
			t.Fatalf("create verification token %d: %v", index, err)
		}
		if err := store.SupersedeEmailVerificationTokens(ctx, verificationUser.ID, latestVerification.ID, createdAt); err != nil {
			t.Fatalf("supersede verification token %d: %v", index, err)
		}
	}
	limitedAt := now.Add(5 * 61 * time.Second)
	limited := domain.EmailVerificationToken{ID: "verification-limited", UserID: verificationUser.ID, TokenHash: []byte("verification-hash-limited"), ExpiresAt: limitedAt.Add(time.Hour), CreatedAt: limitedAt}
	if err := store.CreateEmailVerificationToken(ctx, limited, time.Minute, time.Hour, 5); !errors.Is(err, domain.ErrEmailVerificationLimited) {
		t.Fatalf("limited resend error = %v", err)
	}
	if _, err := store.ConsumeEmailVerificationToken(ctx, verification.TokenHash, latestVerification.CreatedAt.Add(time.Second)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("superseded token error = %v", err)
	}
	verifiedUser, err := store.ConsumeEmailVerificationToken(ctx, latestVerification.TokenHash, latestVerification.CreatedAt.Add(time.Second))
	if err != nil || verifiedUser.EmailVerifiedAt == nil {
		t.Fatalf("verified user = %+v, error = %v", verifiedUser, err)
	}
	if _, err := store.ConsumeEmailVerificationToken(ctx, latestVerification.TokenHash, latestVerification.CreatedAt.Add(2*time.Second)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("reused token error = %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM users WHERE id=$1`, verificationUser.ID); err != nil {
		t.Fatalf("delete verification test user: %v", err)
	}
	avatarTime := now.Add(time.Second)
	ownerAvatar := domain.UserAvatar{Data: []byte("\x89PNG\r\n\x1a\nowner-avatar"), MediaType: "image/png"}
	updatedOwner, err := store.UpdateUserAvatar(ctx, "owner", ownerAvatar, avatarTime)
	if err != nil {
		t.Fatal(err)
	}
	if updatedOwner.AvatarURL != fmt.Sprintf("/api/users/owner/avatar?v=%d", avatarTime.UnixNano()) {
		t.Fatalf("owner avatar URL = %q", updatedOwner.AvatarURL)
	}
	storedAvatar, err := store.UserAvatar(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if storedAvatar.MediaType != ownerAvatar.MediaType || string(storedAvatar.Data) != string(ownerAvatar.Data) {
		t.Fatalf("stored owner avatar = %+v", storedAvatar)
	}
	if err := pool.QueryRow(ctx, `SELECT plan_id FROM api_key_plans WHERE api_key_id='legacy-key'`).Scan(&migratedPlanID); err != nil {
		t.Fatal(err)
	}
	if migratedPlanID != "plan" {
		t.Fatalf("legacy key route = %q", migratedPlanID)
	}
	if err := pool.QueryRow(ctx, `SELECT allocation_mode FROM shared_plans WHERE id='plan'`).Scan(&allocationMode); err != nil {
		t.Fatal(err)
	}
	if allocationMode != domain.AllocationFixed {
		t.Fatalf("legacy plan allocation mode = %q, want fixed", allocationMode)
	}
	legacyAccount, err := store.AccountByID(ctx, "account")
	if err != nil {
		t.Fatal(err)
	}
	if legacyAccount.Name != "openai@example.com" || legacyAccount.MaxConcurrency != 0 || legacyAccount.RPMLimit != 0 {
		t.Fatalf("migrated account configuration = %+v", legacyAccount)
	}
	configuredAccount, err := store.UpdateAccountConfig(ctx, "owner", domain.Account{
		ID: "account", Name: "团队主账号", Notes: "仅用于 Codex", ProxyURLCiphertext: []byte("encrypted-proxy"),
		MaxConcurrency: 6, RPMLimit: 90, CodexFingerprintMode: "session", Status: domain.StatusActive,
	}, audit("account-config-updated", "owner", "account"))
	if err != nil {
		t.Fatal(err)
	}
	if configuredAccount.Name != "团队主账号" || configuredAccount.Notes != "仅用于 Codex" || configuredAccount.MaxConcurrency != 6 || configuredAccount.RPMLimit != 90 || string(configuredAccount.ProxyURLCiphertext) != "encrypted-proxy" {
		t.Fatalf("updated account configuration = %+v", configuredAccount)
	}
	tokenRefreshAudit := domain.AuditEvent{
		ID: "account-token-refreshed", ActorUserID: "owner", Action: "account.token_refreshed",
		ResourceType: "account", ResourceID: "account", Metadata: json.RawMessage(`{}`), CreatedAt: now,
	}
	updatedTokens, err := store.UpdateAccountTokensIfRefreshTokenUnchanged(ctx, "account", []byte("refresh"), []byte("refreshed-access"), []byte("refreshed-refresh"), now.Add(90*time.Minute), &tokenRefreshAudit)
	if err != nil || !updatedTokens {
		t.Fatalf("update account tokens with audit: updated = %v, error = %v", updatedTokens, err)
	}
	var tokenRefreshAction string
	if err := pool.QueryRow(ctx, `SELECT action FROM audit_events WHERE id=$1`, tokenRefreshAudit.ID).Scan(&tokenRefreshAction); err != nil {
		t.Fatal(err)
	}
	if tokenRefreshAction != tokenRefreshAudit.Action {
		t.Fatalf("token refresh audit action = %q, want %q", tokenRefreshAction, tokenRefreshAudit.Action)
	}
	updatedTokens, err = store.UpdateAccountTokensIfRefreshTokenUnchanged(ctx, "account", []byte("refreshed-refresh"), []byte("must-roll-back-access"), []byte("must-roll-back-refresh"), now.Add(2*time.Hour), &tokenRefreshAudit)
	if err == nil || updatedTokens {
		t.Fatalf("duplicate audit should roll back token update: updated = %v, error = %v", updatedTokens, err)
	}
	accountAfterAuditRollback, err := store.AccountByID(ctx, "account")
	if err != nil {
		t.Fatal(err)
	}
	if string(accountAfterAuditRollback.AccessTokenCiphertext) != "refreshed-access" || string(accountAfterAuditRollback.RefreshTokenCiphertext) != "refreshed-refresh" {
		t.Fatalf("tokens changed despite audit rollback: access = %q, refresh = %q", accountAfterAuditRollback.AccessTokenCiphertext, accountAfterAuditRollback.RefreshTokenCiphertext)
	}
	if _, err := pool.Exec(ctx, `UPDATE openai_accounts SET status='refresh_required',last_error='expired credentials' WHERE id='account'`); err != nil {
		t.Fatal(err)
	}
	var planAccountID string
	var planBindingGeneration int64
	var planBoundAt time.Time
	if err := pool.QueryRow(ctx, `SELECT account_id,account_binding_generation,account_bound_at FROM shared_plans WHERE id='plan'`).Scan(&planAccountID, &planBindingGeneration, &planBoundAt); err != nil {
		t.Fatal(err)
	}
	baselineRows, err := pool.Query(ctx, `SELECT window_type,baseline_used_micros,accounting_started_at FROM plan_account_quota_baselines WHERE plan_id='plan' ORDER BY window_type`)
	if err != nil {
		t.Fatal(err)
	}
	type storedBaseline struct {
		windowType string
		used       int64
		startedAt  time.Time
	}
	baselinesBeforeRotation := make([]storedBaseline, 0, 2)
	for baselineRows.Next() {
		var baseline storedBaseline
		if err := baselineRows.Scan(&baseline.windowType, &baseline.used, &baseline.startedAt); err != nil {
			baselineRows.Close()
			t.Fatal(err)
		}
		baselinesBeforeRotation = append(baselinesBeforeRotation, baseline)
	}
	if err := baselineRows.Err(); err != nil {
		baselineRows.Close()
		t.Fatal(err)
	}
	baselineRows.Close()
	rotatedSubscriptionExpiresAt := subscriptionExpiresAt.Add(24 * time.Hour)
	rotatedAccount, err := store.CreateOrRotateAccountAuthorization(ctx, domain.Account{
		ID: "discarded-new-id", OwnerUserID: "owner", Name: "不得覆盖名称", Notes: "不得覆盖备注",
		Email: "rotated@example.com", ChatGPTAccountID: "chatgpt-account", PlanType: "pro",
		SubscriptionExpiresAt: &rotatedSubscriptionExpiresAt,
		AccessTokenCiphertext: []byte("rotated-access"), RefreshTokenCiphertext: []byte("rotated-refresh"),
		ProxyURLCiphertext: []byte("discarded-proxy"), MaxConcurrency: 1, RPMLimit: 2,
		FastPolicy: []domain.FastPolicyRule{{Action: "discarded"}}, CodexFingerprintMode: "off", TokenExpiresAt: now.Add(2 * time.Hour),
		Status: domain.StatusActive, CreatedAt: now.Add(time.Hour),
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if rotatedAccount.ID != "account" || rotatedAccount.Name != "团队主账号" || rotatedAccount.Notes != "仅用于 Codex" || rotatedAccount.Email != "rotated@example.com" || rotatedAccount.PlanType != "pro" || rotatedAccount.SubscriptionExpiresAt == nil || !rotatedAccount.SubscriptionExpiresAt.Equal(rotatedSubscriptionExpiresAt) || string(rotatedAccount.AccessTokenCiphertext) != "rotated-access" || string(rotatedAccount.RefreshTokenCiphertext) != "rotated-refresh" || string(rotatedAccount.ProxyURLCiphertext) != "encrypted-proxy" || rotatedAccount.MaxConcurrency != 6 || rotatedAccount.RPMLimit != 90 || rotatedAccount.Status != domain.StatusActive || rotatedAccount.LastError != "" || !rotatedAccount.CreatedAt.Equal(now) {
		t.Fatalf("rotated account = %+v", rotatedAccount)
	}
	var bindingAfterRotation struct {
		accountID  string
		generation int64
		boundAt    time.Time
	}
	if err := pool.QueryRow(ctx, `SELECT account_id,account_binding_generation,account_bound_at FROM shared_plans WHERE id='plan'`).Scan(&bindingAfterRotation.accountID, &bindingAfterRotation.generation, &bindingAfterRotation.boundAt); err != nil {
		t.Fatal(err)
	}
	if bindingAfterRotation.accountID != planAccountID || bindingAfterRotation.generation != planBindingGeneration || !bindingAfterRotation.boundAt.Equal(planBoundAt) {
		t.Fatalf("Plan binding changed during authorization rotation: before=(%s,%d,%s) after=(%s,%d,%s)", planAccountID, planBindingGeneration, planBoundAt, bindingAfterRotation.accountID, bindingAfterRotation.generation, bindingAfterRotation.boundAt)
	}
	baselineRows, err = pool.Query(ctx, `SELECT window_type,baseline_used_micros,accounting_started_at FROM plan_account_quota_baselines WHERE plan_id='plan' ORDER BY window_type`)
	if err != nil {
		t.Fatal(err)
	}
	baselinesAfterRotation := make([]storedBaseline, 0, 2)
	for baselineRows.Next() {
		var baseline storedBaseline
		if err := baselineRows.Scan(&baseline.windowType, &baseline.used, &baseline.startedAt); err != nil {
			baselineRows.Close()
			t.Fatal(err)
		}
		baselinesAfterRotation = append(baselinesAfterRotation, baseline)
	}
	if err := baselineRows.Err(); err != nil {
		baselineRows.Close()
		t.Fatal(err)
	}
	baselineRows.Close()
	if len(baselinesAfterRotation) != len(baselinesBeforeRotation) {
		t.Fatalf("baseline count changed during authorization rotation: before=%+v after=%+v", baselinesBeforeRotation, baselinesAfterRotation)
	}
	for index := range baselinesBeforeRotation {
		if baselinesAfterRotation[index].windowType != baselinesBeforeRotation[index].windowType || baselinesAfterRotation[index].used != baselinesBeforeRotation[index].used || !baselinesAfterRotation[index].startedAt.Equal(baselinesBeforeRotation[index].startedAt) {
			t.Fatalf("baseline changed during authorization rotation: before=%+v after=%+v", baselinesBeforeRotation, baselinesAfterRotation)
		}
	}
	failedSubscriptionRotation, err := store.CreateOrRotateAccountAuthorization(ctx, domain.Account{
		ID: "another-discarded-id", OwnerUserID: "owner", Name: "仍不得覆盖", Email: "again@example.com",
		ChatGPTAccountID: "chatgpt-account", PlanType: "team", AccessTokenCiphertext: []byte("again-access"),
		RefreshTokenCiphertext: []byte("again-refresh"), CodexFingerprintMode: "device", TokenExpiresAt: now.Add(3 * time.Hour), Status: domain.StatusActive,
		CreatedAt: now.Add(2 * time.Hour),
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if failedSubscriptionRotation.SubscriptionExpiresAt == nil || !failedSubscriptionRotation.SubscriptionExpiresAt.Equal(rotatedSubscriptionExpiresAt) {
		t.Fatalf("failed subscription query cleared existing expiry: %+v", failedSubscriptionRotation.SubscriptionExpiresAt)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO openai_accounts(id,owner_user_id,name,notes,email,chatgpt_account_id,plan_type,access_token_ciphertext,refresh_token_ciphertext,max_concurrency,rpm_limit,token_expires_at,status,created_at,updated_at) VALUES('later-account','owner','稍后绑定账号','','later@example.com','later-chatgpt','plus',$2,$3,0,0,$4,'active',$1,$1)`, now, []byte("access"), []byte("refresh"), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	unboundPlan := domain.Plan{ID: "unbound-plan", OwnerUserID: "owner", Name: "先探索的 Plan", Status: domain.StatusActive, Visibility: domain.VisibilityPrivate, AllocationMode: domain.AllocationFixed, CreatedAt: now}
	unboundOwner := domain.Member{ID: "unbound-owner-member", PlanID: unboundPlan.ID, UserID: "owner", Role: domain.RoleOwner, Status: domain.StatusActive, ShareBasisPoints: 0, CreatedAt: now}
	if err := store.CreatePlan(ctx, unboundPlan, unboundOwner, nil, time.Time{}, audit("create-unbound", "owner", unboundPlan.ID)); err != nil {
		t.Fatal(err)
	}
	unboundDetail, err := store.PlanDetail(ctx, unboundPlan.ID, "owner", now.Truncate(24*time.Hour), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if unboundDetail.Plan.AccountID != "" || unboundDetail.Account != nil {
		t.Fatalf("unbound detail = %+v", unboundDetail)
	}
	if _, err := store.UpdatePlanStatus(ctx, unboundPlan.ID, "owner", domain.StatusArchived, audit("archive-unbound", "owner", unboundPlan.ID)); err != nil {
		t.Fatal(err)
	}
	restoredUnbound, err := store.UpdatePlanStatus(ctx, unboundPlan.ID, "owner", domain.StatusActive, audit("restore-unbound", "owner", unboundPlan.ID))
	if err != nil {
		t.Fatal(err)
	}
	if restoredUnbound.AccountID != "" || restoredUnbound.Status != domain.StatusActive {
		t.Fatalf("restored unbound Plan = %+v", restoredUnbound)
	}
	publishedUnbound, err := store.UpdatePlanPublication(ctx, "owner", unboundPlan.ID, domain.VisibilityPublic, 1, 1000, audit("publish-unbound", "owner", unboundPlan.ID))
	if err != nil {
		t.Fatal(err)
	}
	if publishedUnbound.Visibility != domain.VisibilityPublic || publishedUnbound.AccountID != "" {
		t.Fatalf("published unbound Plan = %+v", publishedUnbound)
	}
	if err := store.CreateUser(ctx, domain.User{ID: "prospective-user", Username: "prospective", Email: "prospective@example.com", PasswordHash: "hash", Status: domain.StatusActive, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	unboundPublicPlans, err := store.ListPublicPlans(ctx, "prospective-user")
	if err != nil {
		t.Fatal(err)
	}
	if len(unboundPublicPlans) != 1 || unboundPublicPlans[0].Plan.ID != unboundPlan.ID || unboundPublicPlans[0].PlanType != "" || unboundPublicPlans[0].SubscriptionExpiresAt != nil {
		t.Fatalf("unbound public Plans = %+v", unboundPublicPlans)
	}
	unboundApplication, err := store.CreateJoinApplication(ctx, domain.JoinApplication{ID: "unbound-application", PlanID: unboundPlan.ID, UserID: "prospective-user", Status: "pending", CreatedAt: now}, audit("apply-unbound", "prospective-user", unboundPlan.ID))
	if err != nil {
		t.Fatal(err)
	}
	unboundApproved, err := store.ReviewJoinApplication(ctx, "owner", "", unboundApplication.ID, true, "unbound-public-member", now, audit("approve-unbound", "owner", unboundPlan.ID))
	if err != nil {
		t.Fatal(err)
	}
	if unboundApproved.Status != "approved" || unboundApproved.MemberID == nil {
		t.Fatalf("approved unbound application = %+v", unboundApproved)
	}
	var unboundApprovalNotification string
	if err := pool.QueryRow(ctx, `SELECT body FROM notifications WHERE user_id='prospective-user' AND type='application_approved'`).Scan(&unboundApprovalNotification); err != nil {
		t.Fatal(err)
	}
	if unboundApprovalNotification != "你的加入申请已通过，等待房主接入 OpenAI 账号后即可开始使用" {
		t.Fatalf("unbound approval notification = %q", unboundApprovalNotification)
	}
	unboundKey := domain.APIKey{ID: "unbound-key", UserID: "owner", Name: "不可路由 Key", KeyPrefix: "sk-sharesub-unbound", KeyHash: []byte("unbound-hash"), KeyCiphertext: []byte("unbound-ciphertext"), Strategy: domain.RouteBalanced, Status: domain.StatusActive, CreatedAt: now}
	if err := store.CreateAPIKey(ctx, unboundKey, []domain.APIKeyRoute{{PlanID: unboundPlan.ID, Priority: 100, Enabled: true}}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("create key for unbound plan error = %v, want forbidden", err)
	}
	// This legacy workflow has already approved a public member, so the
	// publication API correctly refuses to reduce public_slots below one. The
	// remainder of this fixture expects only the original Plan to stay public.
	if _, err := pool.Exec(ctx, `UPDATE shared_plans SET visibility='private',public_slots=0,public_share_basis_points=0 WHERE id=$1`, unboundPlan.ID); err != nil {
		t.Fatal(err)
	}
	bindSignals := []domain.QuotaSignal{
		{WindowType: domain.Window5H, WindowStart: now, ResetAt: now.Add(5 * time.Hour), AccountUsedMicros: 20_000_000},
		{WindowType: domain.Window7D, WindowStart: now, ResetAt: now.Add(7 * 24 * time.Hour), AccountUsedMicros: 30_000_000},
	}
	boundPlan, err := store.RebindPlanAccount(ctx, unboundPlan.ID, "owner", "later-account", bindSignals, now, audit("bind-unbound", "owner", unboundPlan.ID))
	if err != nil {
		t.Fatal(err)
	}
	if boundPlan.AccountID != "later-account" {
		t.Fatalf("bound plan account = %q", boundPlan.AccountID)
	}
	var bindingAction string
	if err := pool.QueryRow(ctx, `SELECT action FROM audit_events WHERE id='bind-unbound'`).Scan(&bindingAction); err != nil {
		t.Fatal(err)
	}
	if bindingAction != "plan.account_bound" {
		t.Fatalf("first binding action = %q", bindingAction)
	}

	if err := store.CreateUser(ctx, domain.User{ID: "applicant", Username: "applicant", Email: "applicant@example.com", PasswordHash: "hash", Status: domain.StatusActive, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateUser(ctx, domain.User{ID: "second", Username: "second", Email: "second@example.com", PasswordHash: "hash", Status: domain.StatusActive, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if updated, err := store.UpdateMemberShare(ctx, "plan", "owner", "owner-member", 0, nil, audit("zero-owner-share", "owner", "plan")); err != nil || updated.ShareBasisPoints != 0 {
		t.Fatalf("set fixed owner share to zero = %+v, %v", updated, err)
	}
	if _, err := store.UpdateMemberShare(ctx, "plan", "owner", "owner-member", 6000, nil, audit("restore-owner-share", "owner", "plan")); err != nil {
		t.Fatal(err)
	}
	zeroInvite := domain.Invite{ID: "zero-fixed-invite", PlanID: "plan", TokenHash: []byte("zero-fixed-token"), ShareBasisPoints: 0, Status: "pending", ExpiresAt: now.Add(time.Hour), CreatedAt: now}
	if err := store.CreateInvite(ctx, "plan", "owner", zeroInvite, audit("zero-fixed-invite", "owner", "plan")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RevokeInvite(ctx, "plan", "owner", zeroInvite.ID, audit("revoke-zero-fixed-invite", "owner", "plan")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdatePlanPublication(ctx, "owner", "plan", domain.VisibilityPublic, 1, 0, audit("publish-plan", "owner", "plan")); err != nil {
		t.Fatal(err)
	}
	publicPlans, err := store.ListPublicPlans(ctx, "applicant")
	if err != nil {
		t.Fatal(err)
	}
	if len(publicPlans) != 1 || publicPlans[0].OwnerAvatarURL != updatedOwner.AvatarURL || publicPlans[0].SubscriptionExpiresAt == nil || !publicPlans[0].SubscriptionExpiresAt.Equal(rotatedSubscriptionExpiresAt) {
		t.Fatalf("public plan owner avatar = %+v", publicPlans)
	}
	application, err := store.CreateJoinApplication(ctx, domain.JoinApplication{ID: "application", PlanID: "plan", UserID: "applicant", Status: "pending", CreatedAt: now}, audit("apply-plan", "applicant", "plan"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReviewJoinApplication(ctx, "owner", unboundPlan.ID, application.ID, true, "wrong-plan-member", now, audit("approve-wrong-plan", "owner", unboundPlan.ID)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-plan application review error = %v", err)
	}
	approved, err := store.ReviewJoinApplication(ctx, "owner", "", application.ID, true, "applicant-member", now, audit("approve-plan", "owner", "plan"))
	if err != nil {
		t.Fatal(err)
	}
	if approved.Status != "approved" || approved.MemberID == nil {
		t.Fatalf("approved application = %+v", approved)
	}
	detail, err := store.PlanDetail(ctx, "plan", "applicant", now.Truncate(24*time.Hour), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Members) != 2 || detail.Members[1].ShareBasisPoints != 0 {
		t.Fatalf("members after approval = %+v", detail.Members)
	}
	if detail.Members[0].AvatarURL != updatedOwner.AvatarURL {
		t.Fatalf("plan owner avatar = %q", detail.Members[0].AvatarURL)
	}
	if detail.Account.Name != "团队主账号" || detail.Account.Notes != "仅用于 Codex" || detail.Account.Email != "again@example.com" || detail.Account.ChatGPTAccountID != "chatgpt-account" || detail.Account.MaxConcurrency != 6 || detail.Account.RPMLimit != 90 || string(detail.Account.ProxyURLCiphertext) != "encrypted-proxy" {
		t.Fatalf("member-visible account configuration = %+v", detail.Account)
	}
	encodedAccount, err := json.Marshal(detail.Account)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encodedAccount), "access_token_ciphertext") || strings.Contains(string(encodedAccount), "refresh_token_ciphertext") || strings.Contains(string(encodedAccount), "proxy_url_ciphertext") {
		t.Fatalf("account JSON exposed encrypted credentials: %s", encodedAccount)
	}
	_, err = store.CreateJoinApplication(ctx, domain.JoinApplication{ID: "second-application", PlanID: "plan", UserID: "second", Status: "pending", CreatedAt: now}, audit("second-apply", "second", "plan"))
	if !errors.Is(err, domain.ErrPublicPlanFull) {
		t.Fatalf("second application error = %v, want public plan full", err)
	}
	_, err = store.UpdatePlanPublication(ctx, "owner", "plan", domain.VisibilityPublic, 2, 5000, audit("over-publish", "owner", "plan"))
	if !errors.Is(err, domain.ErrShareExceeded) {
		t.Fatalf("over-allocation error = %v, want share exceeded", err)
	}

	if _, err := pool.Exec(ctx, `INSERT INTO openai_accounts(id,owner_user_id,name,notes,email,chatgpt_account_id,plan_type,access_token_ciphertext,refresh_token_ciphertext,max_concurrency,rpm_limit,token_expires_at,status,created_at,updated_at) VALUES('shared-account','owner','共享账号','','shared@example.com','shared-chatgpt','plus',$2,$3,0,0,$4,'active',$1,$1)`, now, []byte("access"), []byte("refresh"), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	sharedPlan := domain.Plan{ID: "shared-plan", OwnerUserID: "owner", AccountID: "shared-account", Name: "共享额度测试", Status: domain.StatusActive, Visibility: domain.VisibilityPrivate, AllocationMode: domain.AllocationShared, CreatedAt: now}
	sharedOwner := domain.Member{ID: "shared-owner-member", PlanID: sharedPlan.ID, UserID: "owner", Role: domain.RoleOwner, Status: domain.StatusActive, ShareBasisPoints: 0, CreatedAt: now}
	sharedSignals := []domain.QuotaSignal{
		{WindowType: domain.Window5H, WindowStart: now, ResetAt: now.Add(5 * time.Hour), AccountUsedMicros: 0},
		{WindowType: domain.Window7D, WindowStart: now, ResetAt: now.Add(7 * 24 * time.Hour), AccountUsedMicros: 0},
	}
	if err := store.CreatePlan(ctx, sharedPlan, sharedOwner, sharedSignals, now, audit("create-shared", "owner", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdatePlanPublication(ctx, "owner", sharedPlan.ID, domain.VisibilityPublic, 2, 0, audit("publish-shared", "owner", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	sharedApplication, err := store.CreateJoinApplication(ctx, domain.JoinApplication{ID: "shared-application", PlanID: sharedPlan.ID, UserID: "second", Status: "pending", CreatedAt: now}, audit("apply-shared", "second", sharedPlan.ID))
	if err != nil {
		t.Fatal(err)
	}
	sharedApproved, err := store.ReviewJoinApplication(ctx, "owner", "", sharedApplication.ID, true, "shared-member", now, audit("approve-shared", "owner", sharedPlan.ID))
	if err != nil {
		t.Fatal(err)
	}
	if sharedApproved.Status != "approved" {
		t.Fatalf("shared application status = %q, want approved", sharedApproved.Status)
	}
	sharedDetail, err := store.PlanDetail(ctx, sharedPlan.ID, "second", now.Truncate(24*time.Hour), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if sharedDetail.Plan.AllocationMode != domain.AllocationShared || sharedDetail.Members[1].ShareBasisPoints != 0 {
		t.Fatalf("shared plan detail = %+v", sharedDetail)
	}
	if _, err := store.UpdateMemberShare(ctx, sharedPlan.ID, "owner", "shared-member", 0, nil, audit("share-shared", "owner", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateMemberShare(ctx, sharedPlan.ID, "owner", "shared-member", 1, nil, audit("invalid-share", "owner", sharedPlan.ID)); !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("shared member nonzero share error = %v, want invalid input", err)
	}
	sharedInvite := domain.Invite{ID: "shared-invite", PlanID: sharedPlan.ID, TokenHash: []byte("shared-token"), ShareBasisPoints: 0, Status: "pending", ExpiresAt: now.Add(time.Hour), CreatedAt: now}
	if err := store.CreateInvite(ctx, sharedPlan.ID, "owner", sharedInvite, audit("invite-shared", "owner", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	sharedInvite.ID = "invalid-shared-invite"
	sharedInvite.TokenHash = []byte("invalid-shared-token")
	sharedInvite.ShareBasisPoints = 1
	if err := store.CreateInvite(ctx, sharedPlan.ID, "owner", sharedInvite, audit("invalid-invite", "owner", sharedPlan.ID)); !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("shared invite nonzero share error = %v, want invalid input", err)
	}
	quotaResetAt := time.Now().UTC().Add(time.Hour)
	if _, err := pool.Exec(ctx, `INSERT INTO account_quota_snapshots(account_id,window_type,window_start,reset_at,used_micros,updated_at) VALUES('account','5h',$1,$2,100000000,$1) ON CONFLICT(account_id,window_type) DO UPDATE SET window_start=EXCLUDED.window_start,reset_at=EXCLUDED.reset_at,used_micros=EXCLUDED.used_micros,updated_at=EXCLUDED.updated_at`, now, quotaResetAt); err != nil {
		t.Fatal(err)
	}
	exhausted, err := store.AccountQuotaExhausted(ctx, "account", now)
	if err != nil {
		t.Fatal(err)
	}
	if !exhausted {
		t.Fatal("shared account at 100% was not exhausted")
	}
	if err := store.RecordAccountQuotaSignals(ctx, "plan", "account", 0, []domain.QuotaSignal{{
		WindowType: domain.Window5H, WindowStart: now, ResetAt: quotaResetAt, AccountUsedMicros: 100_000_000,
	}}, now); err != nil {
		t.Fatal(err)
	}

	if err := store.RecordGatewayMetric(ctx, domain.GatewayMetric{
		RequestID: "applicant-request", APIKeyID: "legacy-key", PlanID: "plan", AccountID: "account", MemberID: "applicant-member",
		Model: "gpt-5.6-sol", RequestedModel: "gpt-5.6-sol", UpstreamModel: "gpt-5.6-sol", BillingModel: "gpt-5.6-sol", AccountCostMicros: 125,
		RequestedImageSize: "2448x3264", RequestedImageQuality: "high", OutputImageSize: "1086x1448", OutputImageQuality: "low",
		StatusCode: http.StatusOK, TTFT: 120 * time.Millisecond, Duration: 850 * time.Millisecond,
		TokenUsage: domain.TokenUsage{InputTokens: 1200, OutputTokens: 300, CachedTokens: 400, CacheCreationTokens: 50, ImageInputTokens: 20, ImageOutputTokens: 30, ImageCount: 1}, ImageCount: 1, WebSearchCalls: 2, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordGatewayMetric(ctx, domain.GatewayMetric{
		RequestID: "applicant-request", APIKeyID: "legacy-key", PlanID: "plan", AccountID: "account", MemberID: "applicant-member",
		Model: "gpt-5.6-sol", RequestedModel: "gpt-5.6-sol", UpstreamModel: "gpt-5.6-sol", BillingModel: "gpt-5.6-sol",
		StatusCode: http.StatusOK, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	var idempotentMetricCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM gateway_request_metrics WHERE request_id='applicant-request' AND api_key_id='legacy-key' AND account_id='account'`).Scan(&idempotentMetricCount); err != nil || idempotentMetricCount != 1 {
		t.Fatalf("idempotent metric count = %d, error = %v", idempotentMetricCount, err)
	}
	var requestedSize, requestedQuality, outputSize, outputQuality string
	if err := pool.QueryRow(ctx, `SELECT requested_image_size, requested_image_quality, output_image_size, output_image_quality
		FROM gateway_request_metrics WHERE request_id='applicant-request' AND api_key_id='legacy-key' AND account_id='account'`).
		Scan(&requestedSize, &requestedQuality, &outputSize, &outputQuality); err != nil {
		t.Fatal(err)
	}
	if requestedSize != "2448x3264" || requestedQuality != "high" || outputSize != "1086x1448" || outputQuality != "low" {
		t.Fatalf("image metrics: requested %q %q, output %q %q", requestedSize, requestedQuality, outputSize, outputQuality)
	}
	if err := store.RecordGatewayMetric(ctx, domain.GatewayMetric{
		RequestID: "owner-request", APIKeyID: "legacy-key", PlanID: "plan", AccountID: "account", MemberID: "owner-member",
		Model: "gpt-5.6-terra", RequestedModel: "gpt-5.6-terra", UpstreamModel: "gpt-5.6-terra", BillingModel: "gpt-5.6-terra", AccountCostMicros: 850,
		Endpoint: "/v1/responses", IsStream: true, StatusCode: http.StatusInternalServerError,
		ErrorSource: domain.GatewayErrorSourceUpstream, ErrorCode: "server_error", ErrorMessage: "upstream temporarily unavailable",
		TTFT: 300 * time.Millisecond, Duration: 1300 * time.Millisecond,
		TokenUsage: domain.TokenUsage{InputTokens: 9000, OutputTokens: 1000, CachedTokens: 2000}, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	errorsPage, err := store.PlanRequestErrors(ctx, "plan", "applicant", now.Add(-time.Hour), now.Add(time.Minute), 1, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if errorsPage.Total != 1 || len(errorsPage.Items) != 1 {
		t.Fatalf("plan errors = %+v", errorsPage)
	}
	errorItem := errorsPage.Items[0]
	if errorItem.RequestID != "owner-request" || errorItem.StatusCode != http.StatusInternalServerError || errorItem.ErrorSource != domain.GatewayErrorSourceUpstream || errorItem.ErrorCode != "server_error" || errorItem.ErrorMessage != "upstream temporarily unavailable" || errorItem.Endpoint != "/v1/responses" || !errorItem.IsStream || errorItem.MemberUsername == "" || errorItem.APIKeyPrefix != "sk-sharesub-old" {
		t.Fatalf("plan error item = %+v", errorItem)
	}
	for _, tc := range []struct {
		username string
		total    int64
	}{
		{strings.ToUpper(string([]rune(errorItem.MemberUsername)[:2])), 1},
		{"no-such-member", 0}, {"%", 0},
		// The migrated username user_owner contains one literal underscore.
		{"_", 1}, {"__", 0},
	} {
		filtered, err := store.PlanRequestErrors(ctx, "plan", "applicant", now.Add(-time.Hour), now.Add(time.Minute), 1, 10, tc.username)
		if err != nil || int64(filtered.Total) != tc.total || int64(len(filtered.Items)) != tc.total {
			t.Fatalf("username %q: result=%+v, err=%v", tc.username, filtered, err)
		}
	}
	filteredPage, err := store.PlanRequestErrors(ctx, "plan", "applicant", now.Add(-time.Hour), now.Add(time.Minute), 2, 1, errorItem.MemberUsername)
	if err != nil || filteredPage.Total != 1 || len(filteredPage.Items) != 0 {
		t.Fatalf("filtered pagination=%+v, err=%v", filteredPage, err)
	}

	dashboard, err := store.Dashboard(ctx, "applicant", now.Add(-12*time.Hour), now.Add(-23*time.Hour), now.AddDate(0, 0, -364), now.Add(time.Minute), "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if dashboard.TodayTokens.TotalTokens != 1500 || dashboard.TotalTokens.TotalTokens != 1500 || dashboard.TodayTokens.CachedTokens != 400 {
		t.Fatalf("dashboard token totals = %+v / %+v", dashboard.TodayTokens, dashboard.TotalTokens)
	}
	if dashboard.TodayTokens.CacheCreationTokens != 50 || dashboard.TodayTokens.ImageInputTokens != 20 || dashboard.TodayTokens.ImageOutputTokens != 30 || dashboard.TodayTokens.ImageCount != 1 {
		t.Fatalf("dashboard detailed token totals = %+v", dashboard.TodayTokens)
	}
	if dashboard.Performance.RequestsToday != 1 || dashboard.Performance.SuccessRate != 100 || dashboard.Performance.ActivePlans != 1 {
		t.Fatalf("dashboard performance = %+v", dashboard.Performance)
	}
	if len(dashboard.Trend) != 24 || dashboard.Trend[23].InputTokens != 1200 || dashboard.Trend[23].OutputTokens != 300 {
		t.Fatalf("dashboard trend = %+v", dashboard.Trend)
	}
	if len(dashboard.DailyUsage) != 365 || dashboard.DailyUsage[364].UsageDate != "2026-07-31" || dashboard.DailyUsage[364].RequestCount != 1 || dashboard.DailyUsage[364].TokenUsage.TotalTokens != 1500 {
		t.Fatalf("dashboard daily usage = %+v", dashboard.DailyUsage)
	}
	timezoneBatch := &pgx.Batch{}
	timezoneBatch.Queue(`INSERT INTO users(id,username,email,password_hash,status,created_at,updated_at)
		VALUES('timezone-user','timezone-user','timezone-user@example.com','hash','active',$1,$1)`, now)
	timezoneBatch.Queue(`INSERT INTO plan_members(id,plan_id,user_id,role,status,share_basis_points,created_at,updated_at)
		VALUES('timezone-member','plan','timezone-user','member','active',0,$1,$1)`, now)
	timezoneBatch.Queue(`INSERT INTO api_keys(id,user_id,name,key_prefix,key_hash,key_ciphertext,strategy,status,created_at,updated_at)
		VALUES('timezone-key','timezone-user','Timezone Key','sk-sharesub-timezone',$2,$3,'balanced','active',$1,$1)`, now, []byte("timezone-hash"), []byte("timezone-ciphertext"))
	if err := pool.SendBatch(ctx, timezoneBatch).Close(); err != nil {
		t.Fatal(err)
	}
	for index, createdAt := range []time.Time{
		time.Date(2026, 8, 20, 17, 0, 0, 0, time.UTC),
		time.Date(2026, 8, 21, 1, 0, 0, 0, time.UTC),
	} {
		if err := store.RecordGatewayMetric(ctx, domain.GatewayMetric{
			RequestID: fmt.Sprintf("timezone-request-%d", index), APIKeyID: "timezone-key", PlanID: "plan", AccountID: "account", MemberID: "timezone-member",
			Model: "gpt-5.6-sol", RequestedModel: "gpt-5.6-sol", UpstreamModel: "gpt-5.6-sol", BillingModel: "gpt-5.6-sol",
			StatusCode: http.StatusOK, TokenUsage: domain.TokenUsage{InputTokens: 100, OutputTokens: 50}, CreatedAt: createdAt,
		}); err != nil {
			t.Fatal(err)
		}
	}
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	timezoneNow := time.Date(2026, 8, 21, 10, 0, 0, 0, shanghai)
	timezoneDashboard, err := store.Dashboard(
		ctx,
		"timezone-user",
		time.Date(2026, 8, 21, 0, 0, 0, 0, shanghai),
		timezoneNow.Add(-23*time.Hour),
		time.Date(2025, 8, 22, 0, 0, 0, 0, shanghai),
		timezoneNow,
		"Asia/Shanghai",
	)
	if err != nil {
		t.Fatal(err)
	}
	lastDay := timezoneDashboard.DailyUsage[len(timezoneDashboard.DailyUsage)-1]
	if timezoneDashboard.TodayTokens.TotalTokens != 300 || lastDay.UsageDate != "2026-08-21" || lastDay.RequestCount != 2 || lastDay.TokenUsage.TotalTokens != timezoneDashboard.TodayTokens.TotalTokens {
		t.Fatalf("timezone dashboard today = %+v, last day = %+v", timezoneDashboard.TodayTokens, lastDay)
	}
	for _, query := range []string{
		`DELETE FROM gateway_request_metrics WHERE member_id='timezone-member'`,
		`DELETE FROM api_keys WHERE id='timezone-key'`,
		`DELETE FROM plan_members WHERE id='timezone-member'`,
		`DELETE FROM users WHERE id='timezone-user'`,
	} {
		if _, err := pool.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	usageDetail, err := store.PlanDetail(ctx, "plan", "applicant", now.Truncate(24*time.Hour), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	memberShares := make(map[string]int64)
	for _, memberQuota := range usageDetail.Insights.MemberQuotas {
		for _, window := range memberQuota.Windows {
			if window.WindowType == domain.Window5H {
				memberShares[memberQuota.MemberID] = window.UsedMicros
			}
		}
	}
	if memberShares["owner-member"] != 87_179_487 || memberShares["applicant-member"] != 12_820_512 {
		t.Fatalf("member 5h cost shares = %+v", memberShares)
	}
	if len(usageDetail.Insights.ModelUsage) != 2 || usageDetail.Insights.ModelUsage[0].Model != "gpt-5.6-terra" || usageDetail.Insights.ModelUsage[1].EstimatedCostMicros != 125 {
		t.Fatalf("plan model usage = %+v", usageDetail.Insights.ModelUsage)
	}
	if len(usageDetail.Insights.TokenTrend) != 25 || usageDetail.Insights.TokenTrend[24].InputTokens != 10200 || usageDetail.Insights.TokenTrend[24].OutputTokens != 1300 {
		t.Fatalf("plan token trend = %+v", usageDetail.Insights.TokenTrend)
	}
	for _, point := range usageDetail.Insights.TokenTrend {
		if point.BucketStart.Minute() != 0 || point.BucketStart.Second() != 0 || point.BucketStart.Nanosecond() != 0 {
			t.Fatalf("plan token trend bucket is not aligned to the hour: %s", point.BucketStart)
		}
	}
	if len(usageDetail.Insights.RecentUsage) != 2 || usageDetail.Insights.RecentUsage[0].MemberID != "owner-member" || len(usageDetail.Insights.RecentUsage[0].Trend) != 25 {
		t.Fatalf("plan recent usage = %+v", usageDetail.Insights.RecentUsage)
	}
	adminOverview, err := store.AdminOverview(ctx, now.Add(-24*time.Hour))
	if err != nil || adminOverview.UserCount != 5 || adminOverview.Requests24H != 2 || adminOverview.Tokens24H != 11500 {
		t.Fatalf("admin overview = %+v, error = %v", adminOverview, err)
	}
	if err := store.TouchAPIKey(ctx, "legacy-key", now); err != nil {
		t.Fatal(err)
	}
	adminUsers, err := store.AdminListUsers(ctx)
	if err != nil || len(adminUsers) != 5 {
		t.Fatalf("admin users = %+v, error = %v", adminUsers, err)
	}
	var ownerLastUsedAt *time.Time
	for _, item := range adminUsers {
		if item.ID == "owner" {
			ownerLastUsedAt = item.LastUsedAt
		}
	}
	if ownerLastUsedAt == nil || !ownerLastUsedAt.Equal(now) {
		t.Fatalf("admin owner last used at = %v, want %v", ownerLastUsedAt, now)
	}
	adminAccounts, err := store.AdminListAccounts(ctx)
	if err != nil || len(adminAccounts) != 3 {
		t.Fatalf("admin accounts = %+v, error = %v", adminAccounts, err)
	}
	adminPlans, err := store.AdminListPlans(ctx, now.Add(-24*time.Hour))
	var adminPlanTokens int64
	var adminPlanLastUsedAt *time.Time
	for _, item := range adminPlans {
		if item.ID == "plan" {
			adminPlanTokens = item.TotalTokens24H
			adminPlanLastUsedAt = item.LastUsedAt
		}
	}
	if err != nil || len(adminPlans) != 3 || adminPlanTokens != 11500 || adminPlanLastUsedAt == nil || !adminPlanLastUsedAt.Equal(now) {
		t.Fatalf("admin plans = %+v, error = %v", adminPlans, err)
	}
	adminKeys, err := store.AdminListAPIKeys(ctx)
	if err != nil || len(adminKeys) != 2 || adminKeys[0].KeyPrefix != "sk-sharesub-old" || adminKeys[1].KeyPrefix != "sk-sharesub-no-snapshot" {
		t.Fatalf("admin keys = %+v, error = %v", adminKeys, err)
	}

	if err := store.CreateUser(ctx, domain.User{ID: "invitee", Username: "invitee", Email: "invitee@example.com", PasswordHash: "hash", Status: domain.StatusActive, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	pendingInvite := domain.Invite{ID: "pending-lifecycle-invite", PlanID: sharedPlan.ID, TokenHash: []byte("pending-lifecycle-token"), ShareBasisPoints: 0, Status: "pending", ExpiresAt: now.Add(time.Hour), CreatedAt: now}
	if err := store.CreateInvite(ctx, sharedPlan.ID, "owner", pendingInvite, audit("create-pending-lifecycle", "owner", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RevokeInvite(ctx, sharedPlan.ID, "owner", pendingInvite.ID, audit("revoke-pending-lifecycle", "owner", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RevokeInvite(ctx, sharedPlan.ID, "owner", "shared-invite", audit("revoke-shared-invite", "owner", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}

	lifecycleInvite := domain.Invite{ID: "lifecycle-invite", PlanID: sharedPlan.ID, TokenHash: []byte("lifecycle-token"), ShareBasisPoints: 0, Status: "pending", ExpiresAt: now.Add(time.Hour), CreatedAt: now}
	if err := store.CreateInvite(ctx, sharedPlan.ID, "owner", lifecycleInvite, audit("create-lifecycle-invite", "owner", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	preview, err := store.InvitePreview(ctx, lifecycleInvite.TokenHash, now)
	if err != nil {
		t.Fatal(err)
	}
	if preview.PlanID != sharedPlan.ID || preview.OwnerUsername != "user_owner" {
		t.Fatalf("invite preview = %+v", preview)
	}
	invitee := domain.User{ID: "invitee", Username: "invitee", Email: "invitee@example.com", Status: domain.StatusActive}
	joined, err := store.AcceptInvite(ctx, lifecycleInvite.TokenHash, invitee, "invitee-member", now, audit("accept-lifecycle-invite", "invitee", sharedPlan.ID))
	if err != nil {
		t.Fatal(err)
	}
	if joined.ID != "invitee-member" {
		t.Fatalf("joined member = %+v", joined)
	}
	if _, err := store.AcceptInvite(ctx, lifecycleInvite.TokenHash, domain.User{ID: "second", Username: "second", Email: "second@example.com", Status: domain.StatusActive}, "second-invite-member", now, audit("accept-used-invite", "second", sharedPlan.ID)); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second invite acceptance error = %v, want conflict", err)
	}
	inviteeKey := domain.APIKey{ID: "invitee-key", UserID: invitee.ID, Name: "邀请成员 Key", KeyPrefix: "sk-sharesub-invitee", KeyHash: []byte("invitee-key-hash"), Strategy: domain.RoutePriority, FastPolicy: []domain.FastPolicyRule{{ServiceTier: "priority", Action: "force_priority", UserIDs: []string{}, ModelWhitelist: []string{}, FallbackAction: "pass"}}, Status: domain.StatusActive, CreatedAt: now}
	if err := store.CreateAPIKey(ctx, inviteeKey, []domain.APIKeyRoute{{PlanID: sharedPlan.ID, Priority: 1, Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	resolvedInviteeKey, err := store.ResolveGatewayRoutes(ctx, inviteeKey.KeyHash, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(resolvedInviteeKey.Candidates) != 1 || len(resolvedInviteeKey.Candidates[0].APIKeyFastPolicy) != 1 || resolvedInviteeKey.Candidates[0].APIKeyFastPolicy[0].Action != "force_priority" {
		t.Fatalf("resolved API key Fast policy = %+v", resolvedInviteeKey)
	}
	if err := store.RemovePlanMember(ctx, sharedPlan.ID, invitee.ID, joined.ID, audit("invitee-left", invitee.ID, sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	var routeEnabled bool
	if err := pool.QueryRow(ctx, `SELECT enabled FROM api_key_plans WHERE api_key_id=$1 AND plan_id=$2`, inviteeKey.ID, sharedPlan.ID).Scan(&routeEnabled); err != nil {
		t.Fatal(err)
	}
	if routeEnabled {
		t.Fatal("member route remained enabled after leaving")
	}
	rejoinInvite := domain.Invite{ID: "rejoin-invite", PlanID: sharedPlan.ID, TokenHash: []byte("rejoin-token"), ShareBasisPoints: 0, Status: "pending", ExpiresAt: now.Add(2 * time.Hour), CreatedAt: now.Add(time.Minute)}
	if err := store.CreateInvite(ctx, sharedPlan.ID, "owner", rejoinInvite, audit("create-rejoin", "owner", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	rejoined, err := store.AcceptInvite(ctx, rejoinInvite.TokenHash, invitee, "unused-new-member-id", now.Add(time.Minute), audit("accept-rejoin", invitee.ID, sharedPlan.ID))
	if err != nil {
		t.Fatal(err)
	}
	if rejoined.ID != joined.ID {
		t.Fatalf("reactivated member id = %q, want %q", rejoined.ID, joined.ID)
	}
	if err := pool.QueryRow(ctx, `SELECT enabled FROM api_key_plans WHERE api_key_id=$1 AND plan_id=$2`, inviteeKey.ID, sharedPlan.ID).Scan(&routeEnabled); err != nil {
		t.Fatal(err)
	}
	if routeEnabled {
		t.Fatal("old API route was silently enabled after rejoining")
	}
	if err := store.RemovePlanMember(ctx, sharedPlan.ID, "owner", joined.ID, audit("owner-removed-invitee", "owner", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	if err := store.RemovePlanMember(ctx, sharedPlan.ID, "owner", "shared-owner-member", audit("remove-owner-invalid", "owner", sharedPlan.ID)); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("remove Plan owner error = %v, want conflict", err)
	}

	duplicatePlan := domain.Plan{ID: "duplicate-account-plan", OwnerUserID: "owner", AccountID: sharedPlan.AccountID, Name: "重复账号", Status: domain.StatusActive, Visibility: domain.VisibilityPrivate, AllocationMode: domain.AllocationShared, CreatedAt: now}
	duplicateOwner := domain.Member{ID: "duplicate-owner", PlanID: duplicatePlan.ID, UserID: "owner", Role: domain.RoleOwner, Status: domain.StatusActive, CreatedAt: now}
	if err := store.CreatePlan(ctx, duplicatePlan, duplicateOwner, sharedSignals, now, audit("duplicate-account-plan", "owner", duplicatePlan.ID)); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second Plan for account error = %v, want conflict", err)
	}

	signal := domain.QuotaSignal{WindowType: domain.Window5H, WindowStart: now, ResetAt: now.Add(5 * time.Hour), AccountUsedMicros: 100_000_000}
	if err := store.RecordGatewayMetric(ctx, domain.GatewayMetric{
		RequestID: "shared-quota-cost", APIKeyID: "invitee-key", PlanID: sharedPlan.ID, AccountID: sharedPlan.AccountID,
		MemberID: "shared-member", AccountBindingGeneration: 1, Model: "gpt-5.6-sol",
		RequestedModel: "gpt-5.6-sol", UpstreamModel: "gpt-5.6-sol", BillingModel: "gpt-5.6-sol",
		StatusCode: http.StatusOK, AccountCostMicros: 1, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordAccountQuotaSignals(ctx, sharedPlan.ID, sharedPlan.AccountID, 1, []domain.QuotaSignal{signal}, now); err != nil {
		t.Fatal(err)
	}
	quotaCheckAt := now.Add(time.Second)
	if exhausted, err := store.MemberQuotaExhausted(ctx, "shared-member", sharedPlan.ID, sharedPlan.AccountID, 1, 10000, quotaCheckAt); err != nil || !exhausted {
		t.Fatalf("old account member quota exhausted = %v, %v", exhausted, err)
	}
	resetSignals := []domain.QuotaSignal{
		{WindowType: domain.Window5H, WindowStart: now, ResetAt: signal.ResetAt, AccountUsedMicros: 0},
		{WindowType: domain.Window7D, WindowStart: now, ResetAt: now.Add(7 * 24 * time.Hour), AccountUsedMicros: 0},
	}
	if err := store.RecordQuotaResetSignals(ctx, sharedPlan.ID, sharedPlan.AccountID, 1, resetSignals, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var resetUsedMicros int64
	if err := pool.QueryRow(ctx, `SELECT used_micros FROM account_quota_snapshots WHERE account_id=$1 AND window_type=$2`, sharedPlan.AccountID, domain.Window5H).Scan(&resetUsedMicros); err != nil {
		t.Fatal(err)
	}
	if resetUsedMicros != 0 {
		t.Fatalf("reset account used micros = %d, want 0", resetUsedMicros)
	}
	if exhausted, err := store.MemberQuotaExhausted(ctx, "shared-member", sharedPlan.ID, sharedPlan.AccountID, 1, 10000, now.Add(time.Minute)); err != nil || exhausted {
		t.Fatalf("member quota after official reset exhausted = %v, %v", exhausted, err)
	}
	if _, err := store.ConvertPlanToFixed(ctx, sharedPlan.ID, "owner", []domain.MemberShareAllocation{{MemberID: "missing-member", ShareBasisPoints: 1000}}, audit("invalid-convert-shared", "owner", sharedPlan.ID)); !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("invalid conversion member error = %v, want invalid input", err)
	}
	converted, err := store.ConvertPlanToFixed(ctx, sharedPlan.ID, "owner", []domain.MemberShareAllocation{
		{MemberID: "shared-owner-member", ShareBasisPoints: 3000},
		{MemberID: "shared-member", ShareBasisPoints: 4000},
	}, audit("convert-shared", "owner", sharedPlan.ID))
	if err != nil {
		t.Fatal(err)
	}
	if converted.AllocationMode != domain.AllocationFixed || converted.PublicShareBasisPoints != 0 {
		t.Fatalf("converted Plan = %+v", converted)
	}
	var ownerShare, memberShare int
	if err := pool.QueryRow(ctx, `SELECT share_basis_points FROM plan_members WHERE id='shared-owner-member'`).Scan(&ownerShare); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT share_basis_points FROM plan_members WHERE id='shared-member'`).Scan(&memberShare); err != nil {
		t.Fatal(err)
	}
	if ownerShare != 3000 || memberShare != 4000 {
		t.Fatalf("converted shares = owner %d, member %d", ownerShare, memberShare)
	}
	if _, err := store.ConvertPlanToFixed(ctx, sharedPlan.ID, "owner", nil, audit("duplicate-convert-shared", "owner", sharedPlan.ID)); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate conversion error = %v, want conflict", err)
	}

	transferred, err := store.TransferPlanOwnership(ctx, sharedPlan.ID, "owner", "shared-member", audit("transfer-shared", "owner", sharedPlan.ID))
	if err != nil {
		t.Fatal(err)
	}
	if transferred.OwnerUserID != "second" {
		t.Fatalf("transferred Plan = %+v", transferred)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO openai_accounts(id,owner_user_id,name,notes,email,chatgpt_account_id,plan_type,access_token_ciphertext,refresh_token_ciphertext,max_concurrency,rpm_limit,token_expires_at,status,created_at,updated_at) VALUES('second-account','second','接管账号','','second-openai@example.com','second-chatgpt','plus',$2,$3,0,0,$4,'active',$1,$1)`, now, []byte("access"), []byte("refresh"), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	rebindSignals := []domain.QuotaSignal{
		{WindowType: domain.Window5H, WindowStart: now, ResetAt: now.Add(5 * time.Hour), AccountUsedMicros: 10_000_000},
		{WindowType: domain.Window7D, WindowStart: now, ResetAt: now.Add(7 * 24 * time.Hour), AccountUsedMicros: 15_000_000},
	}
	rebound, err := store.RebindPlanAccount(ctx, sharedPlan.ID, "second", "second-account", rebindSignals, now, audit("rebind-shared", "second", sharedPlan.ID))
	if err != nil {
		t.Fatal(err)
	}
	if rebound.AccountID != "second-account" {
		t.Fatalf("rebound Plan = %+v", rebound)
	}
	if exhausted, err := store.MemberQuotaExhausted(ctx, "shared-member", sharedPlan.ID, "second-account", 2, 10000, now); err != nil || exhausted {
		t.Fatalf("new account inherited old quota: exhausted=%v err=%v", exhausted, err)
	}
	if _, err := store.PlanQuotaCredential(ctx, sharedPlan.ID, "second"); err != nil {
		t.Fatal(err)
	}
	if credential, err := store.PlanQuotaCredentialForMember(ctx, sharedPlan.ID, "owner"); err != nil {
		t.Fatal(err)
	} else if credential.AccountBindingGeneration != 2 {
		t.Fatalf("member-triggered quota credential generation = %d, want 2", credential.AccountBindingGeneration)
	}
	quotaRefreshEvent := audit("quota-refreshed-hidden", "owner", sharedPlan.ID)
	quotaRefreshEvent.Action = "plan.quota_refreshed"
	if err := store.RecordAuditEvent(ctx, quotaRefreshEvent); err != nil {
		t.Fatal(err)
	}
	events, err := store.ListPlanAuditEvents(ctx, sharedPlan.ID, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) < 6 {
		t.Fatalf("Plan audit events = %d, want lifecycle history", len(events))
	}
	for _, event := range events {
		if event.Action == "plan.quota_refreshed" {
			t.Fatalf("Plan audit events unexpectedly include quota refresh: %+v", event)
		}
	}
	notifications, err := store.ListNotifications(ctx, "second")
	if err != nil {
		t.Fatal(err)
	}
	if notifications.UnreadCount == 0 || len(notifications.Items) == 0 {
		t.Fatalf("notifications = %+v", notifications)
	}
	if _, err := store.ReadAllNotifications(ctx, "second", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	archivedRouteKey := domain.APIKey{ID: "archived-route-key", UserID: "second", Name: "归档路由 Key", KeyPrefix: "sk-sharesub-archived-route", KeyHash: []byte("archived-route-key-hash"), Strategy: domain.RoutePriority, Status: domain.StatusActive, CreatedAt: now}
	archivedRoute := domain.APIKeyRoute{PlanID: sharedPlan.ID, Priority: 10, Enabled: true}
	if err := store.CreateAPIKey(ctx, archivedRouteKey, []domain.APIKeyRoute{archivedRoute}); err != nil {
		t.Fatal(err)
	}

	if _, err := store.UpdatePlanStatus(ctx, sharedPlan.ID, "owner", domain.StatusArchived, audit("archive-forbidden", "owner", sharedPlan.ID)); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("former owner archive error = %v, want forbidden", err)
	}
	if _, err := store.UpdatePlanStatus(ctx, sharedPlan.ID, "second", domain.StatusArchived, audit("archive-shared", "second", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	updatedArchivedRouteKey, err := store.UpdateAPIKey(ctx, "second", domain.APIKey{ID: archivedRouteKey.ID, Name: "归档后改名", Strategy: domain.RouteBalanced}, []domain.APIKeyRoute{archivedRoute})
	if err != nil {
		t.Fatal(err)
	}
	if updatedArchivedRouteKey.Name != "归档后改名" || len(updatedArchivedRouteKey.Routes) != 1 || updatedArchivedRouteKey.Routes[0].PlanID != sharedPlan.ID {
		t.Fatalf("updated key with archived route = %+v", updatedArchivedRouteKey)
	}
	newArchivedKey := domain.APIKey{ID: "new-archived-key", UserID: "second", Name: "新增归档路由", KeyPrefix: "sk-sharesub-new-archived", KeyHash: []byte("new-archived-key-hash"), Strategy: domain.RoutePriority, Status: domain.StatusActive, CreatedAt: now}
	if err := store.CreateAPIKey(ctx, newArchivedKey, []domain.APIKeyRoute{archivedRoute}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("create key for archived Plan error = %v, want forbidden", err)
	}
	if _, err := store.PlanQuotaCredential(ctx, sharedPlan.ID, "second"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("archived Plan quota credential error = %v, want not found", err)
	}
	if _, err := store.PlanQuotaCredentialForMember(ctx, sharedPlan.ID, "owner"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("archived Plan member quota credential error = %v, want not found", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO shared_plans(id,owner_user_id,account_id,name,status,visibility,allocation_mode,account_binding_generation,account_bound_at,archived_at,created_at,updated_at) VALUES('legacy-duplicate-plan','second','second-account','旧归档 Plan','archived','private','shared',1,$1,$1,$1,$1)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO plan_members(id,plan_id,user_id,role,status,share_basis_points,created_at,updated_at) VALUES('legacy-duplicate-owner','legacy-duplicate-plan','second','owner','active',0,$1,$1)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdatePlanStatus(ctx, sharedPlan.ID, "second", domain.StatusActive, audit("restore-duplicate-account", "second", sharedPlan.ID)); !errors.Is(err, domain.ErrAccountAlreadyBound) {
		t.Fatalf("restore duplicate account Plan error = %v, want account already bound", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM shared_plans WHERE id='legacy-duplicate-plan'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdatePlanStatus(ctx, sharedPlan.ID, "second", domain.StatusActive, audit("restore-shared", "second", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdatePlanStatus(ctx, sharedPlan.ID, "second", domain.StatusArchived, audit("archive-shared-final", "second", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePlan(ctx, sharedPlan.ID, "second", audit("delete-shared", "second", sharedPlan.ID)); err != nil {
		t.Fatal(err)
	}
	var deleteAuditExists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM audit_events WHERE id='delete-shared')`).Scan(&deleteAuditExists); err != nil || !deleteAuditExists {
		t.Fatalf("delete audit exists = %v, %v", deleteAuditExists, err)
	}

	cleanupNow := now.Add(91 * 24 * time.Hour)
	if _, err := pool.Exec(ctx, `INSERT INTO email_verification_tokens(id,user_id,token_hash,expires_at,created_at) VALUES('recent-expired-verification','registered',$1,$2,$3)`, []byte("recent-expired-verification-hash"), cleanupNow.Add(-5*time.Minute), cleanupNow.Add(-50*time.Minute)); err != nil {
		t.Fatal(err)
	}
	cleaned, err := store.CleanupResources(ctx, cleanupNow, RetentionPolicy{
		GatewayMetrics: 90 * 24 * time.Hour,
		AuditEvents:    365 * 24 * time.Hour, ReadNotifications: 90 * 24 * time.Hour,
		TerminalRecords: 90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cleaned.GatewayMetrics != 2 {
		t.Fatalf("cleaned gateway metrics = %d, want 2", cleaned.GatewayMetrics)
	}
	var recentExpiredVerificationExists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM email_verification_tokens WHERE id='recent-expired-verification')`).Scan(&recentExpiredVerificationExists); err != nil || !recentExpiredVerificationExists {
		t.Fatalf("recent expired verification retained for rate limit = %v, %v", recentExpiredVerificationExists, err)
	}
	dashboard, err = store.Dashboard(ctx, "applicant", cleanupNow.Add(-12*time.Hour), cleanupNow.Add(-23*time.Hour), cleanupNow.AddDate(0, 0, -364), cleanupNow, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if dashboard.TodayTokens.TotalTokens != 0 || dashboard.TotalTokens.TotalTokens != 1500 {
		t.Fatalf("rolled-up dashboard totals = today %+v, total %+v", dashboard.TodayTokens, dashboard.TotalTokens)
	}
	if dashboard.TotalTokens.CacheCreationTokens != 50 || dashboard.TotalTokens.ImageCount != 1 {
		t.Fatalf("rolled-up detailed dashboard totals = %+v", dashboard.TotalTokens)
	}
	var rolledUpDailyTokens int64
	for _, usage := range dashboard.DailyUsage {
		rolledUpDailyTokens += usage.TokenUsage.TotalTokens
	}
	if len(dashboard.DailyUsage) != 365 || rolledUpDailyTokens != 1500 {
		t.Fatalf("rolled-up dashboard daily usage = %+v", dashboard.DailyUsage)
	}
	ranking, err := store.memberUsageRanking(ctx, "plan", now.Add(-time.Hour), cleanupNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(ranking) != 2 || ranking[0].TokenUsage.TotalTokens != 10_000 || ranking[1].TokenUsage.TotalTokens != 1500 {
		t.Fatalf("rolled-up member ranking = %+v", ranking)
	}
	bootstrapUser := domain.User{ID: "bootstrap-admin", Username: "admin", Email: "admin@underelay.com", PasswordHash: "bootstrap-hash", Status: domain.StatusActive, Role: domain.RoleAdmin, MustChangePassword: true, CreatedAt: cleanupNow}
	created, err := store.EnsureBootstrapAdmin(ctx, bootstrapUser)
	if err != nil || !created {
		t.Fatalf("create bootstrap admin = %t, error = %v", created, err)
	}
	created, err = store.EnsureBootstrapAdmin(ctx, domain.User{ID: "second-bootstrap", Username: "admin2", Email: "second-admin@example.com", PasswordHash: "other-hash", Status: domain.StatusActive, Role: domain.RoleAdmin, MustChangePassword: true, CreatedAt: cleanupNow})
	if err != nil || created {
		t.Fatalf("repeat bootstrap admin = %t, error = %v", created, err)
	}
	currentSessionHash := []byte("current-session-hash")
	if err := store.CreateSession(ctx, "bootstrap-current-session", bootstrapUser.ID, currentSessionHash, cleanupNow.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(ctx, "bootstrap-other-session", bootstrapUser.ID, []byte("other-session-hash"), cleanupNow.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	changedAdmin, err := store.UpdatePassword(ctx, bootstrapUser.ID, "changed-hash", false, currentSessionHash)
	if err != nil || changedAdmin.MustChangePassword || changedAdmin.PasswordHash != "changed-hash" {
		t.Fatalf("change bootstrap password = %+v, error = %v", changedAdmin, err)
	}
	var remainingSessions int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_sessions WHERE user_id=$1`, bootstrapUser.ID).Scan(&remainingSessions); err != nil || remainingSessions != 1 {
		t.Fatalf("remaining bootstrap sessions = %d, error = %v", remainingSessions, err)
	}
	var remainingSessionHash []byte
	if err := pool.QueryRow(ctx, `SELECT token_hash FROM user_sessions WHERE user_id=$1`, bootstrapUser.ID).Scan(&remainingSessionHash); err != nil || !bytes.Equal(remainingSessionHash, currentSessionHash) {
		t.Fatalf("remaining bootstrap session hash = %q, error = %v", remainingSessionHash, err)
	}
	resetAdmin, err := store.ResetAdminPassword(ctx, bootstrapUser.Email, "reset-hash")
	if err != nil || resetAdmin.Role != domain.RoleAdmin || !resetAdmin.MustChangePassword || resetAdmin.PasswordHash != "reset-hash" {
		t.Fatalf("reset bootstrap admin = %+v, error = %v", resetAdmin, err)
	}
}

func TestQuotaResetVoteWorkflow(t *testing.T) {
	databaseURL := os.Getenv("SHARESUB_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("SHARESUB_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := fmt.Sprintf("sharesub_vote_test_%d", time.Now().UnixNano())
	identifier := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(ctx, "DROP SCHEMA "+identifier+" CASCADE") }()
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	store := &Store{pool: pool}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 23, 10, 0, 0, 0, time.UTC)
	for _, user := range []struct{ id, name string }{{"vote-owner", "owner"}, {"vote-a", "alice"}, {"vote-b", "bob"}} {
		if err := store.CreateUser(ctx, domain.User{ID: user.id, Username: user.name, Email: user.id + "@example.com", PasswordHash: "hash", Status: domain.StatusActive, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO openai_accounts(id,owner_user_id,name,notes,email,chatgpt_account_id,plan_type,access_token_ciphertext,refresh_token_ciphertext,max_concurrency,rpm_limit,token_expires_at,status,created_at,updated_at)
		VALUES('vote-account','vote-owner','Vote account','','vote@example.com','vote-chatgpt','plus',$2,$3,0,0,$4,'active',$1,$1)`, now, []byte("access"), []byte("refresh"), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO shared_plans(id,owner_user_id,account_id,name,status,visibility,allocation_mode,account_binding_generation,account_bound_at,created_at,updated_at)
		VALUES('vote-plan','vote-owner','vote-account','Vote plan','active','private','fixed',1,$1,$1,$1)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO plan_members(id,plan_id,user_id,role,status,share_basis_points,created_at,updated_at) VALUES
		('vote-owner-member','vote-plan','vote-owner','owner','active',4000,$1,$1),
		('vote-a-member','vote-plan','vote-a','member','active',3000,$1,$1),
		('vote-b-member','vote-plan','vote-b','member','active',3000,$1,$1)`, now); err != nil {
		t.Fatal(err)
	}
	event := func(id, actor, action string) domain.AuditEvent {
		return domain.AuditEvent{ID: id, ActorUserID: actor, Action: action, ResourceType: "plan", ResourceID: "vote-plan", Metadata: json.RawMessage(`{}`), CreatedAt: now}
	}
	vote := domain.QuotaResetVote{ID: "vote-1", PlanID: "vote-plan", CreatedAt: now, ExpiresAt: now.Add(2 * time.Hour)}
	created, execute, err := store.CreateQuotaResetVote(ctx, vote, "vote-a", event("vote-start", "vote-a", "plan.quota_reset_vote_started"))
	if err != nil {
		t.Fatal(err)
	}
	if execute || created.SupportWeightBasisPoints != 3000 || created.Status != "active" {
		t.Fatalf("created vote = %+v, execute = %v", created, execute)
	}
	passed, execute, err := store.CastQuotaResetVote(ctx, "vote-plan", vote.ID, "vote-b", "support", now.Add(time.Minute), event("vote-passed", "vote-b", "plan.quota_reset_vote_passed"))
	if err != nil {
		t.Fatal(err)
	}
	if !execute || passed.Status != "executing" || passed.SupportWeightBasisPoints != 6000 {
		t.Fatalf("passed vote = %+v, execute = %v", passed, execute)
	}
	votedLease := domain.QuotaResetExecutionLease{OperationID: "vote-operation", PlanID: "vote-plan", AccountID: "vote-account", AccountBindingGeneration: 1, VoteID: vote.ID, AcquiredAt: now.Add(time.Minute)}
	if err := store.ReserveVotedQuotaReset(ctx, votedLease); err != nil {
		t.Fatalf("reserve voted reset: %v", err)
	}
	manualLease := domain.QuotaResetExecutionLease{OperationID: "manual-operation", PlanID: "vote-plan", AccountID: "vote-account", AccountBindingGeneration: 1, AcquiredAt: now.Add(time.Minute)}
	if err := store.ReserveManualQuotaReset(ctx, manualLease, "owner_reset", event("manual-conflict", "vote-owner", "plan.quota_reset_vote_cancelled")); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("manual reset during voted execution error = %v, want conflict", err)
	}
	if err := store.ReleaseQuotaResetExecution(ctx, "vote-plan", votedLease.OperationID); err != nil {
		t.Fatal(err)
	}
	completed, err := store.CompleteQuotaResetVote(ctx, vote.ID, "succeeded", 2, "rate_limit_reset_credit_redeemed", now.Add(2*time.Minute), event("vote-reset", "vote-b", "plan.quota_reset"))
	if err != nil {
		t.Fatal(err)
	}
	if completed.Status != "succeeded" || completed.WindowsReset != 2 {
		t.Fatalf("completed vote = %+v", completed)
	}
	state, err := store.QuotaResetVote(ctx, "vote-plan", "vote-a", now.Add(3*time.Minute))
	if err != nil || state == nil || state.Status != "succeeded" {
		t.Fatalf("stored vote = %+v, error = %v", state, err)
	}
	manualLease = domain.QuotaResetExecutionLease{OperationID: "manual-operation-2", PlanID: "vote-plan", AccountID: "vote-account", AccountBindingGeneration: 1, AcquiredAt: now.Add(3 * time.Minute)}
	if err := store.ReserveManualQuotaReset(ctx, manualLease, "owner_reset", event("manual-reserved", "vote-owner", "plan.quota_reset_vote_cancelled")); err != nil {
		t.Fatalf("reserve manual reset: %v", err)
	}
	blockedVote := domain.QuotaResetVote{ID: "vote-blocked", PlanID: "vote-plan", CreatedAt: now.Add(3 * time.Minute), ExpiresAt: now.Add(2*time.Hour + 3*time.Minute)}
	if _, _, err := store.CreateQuotaResetVote(ctx, blockedVote, "vote-a", event("vote-blocked-start", "vote-a", "plan.quota_reset_vote_started")); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("create vote during manual reset error = %v, want conflict", err)
	}
	if err := store.ReleaseQuotaResetExecution(ctx, "vote-plan", manualLease.OperationID); err != nil {
		t.Fatal(err)
	}
	expiringVote := domain.QuotaResetVote{ID: "vote-expiring", PlanID: "vote-plan", CreatedAt: now.Add(4 * time.Minute), ExpiresAt: now.Add(5 * time.Minute)}
	if _, execute, err := store.CreateQuotaResetVote(ctx, expiringVote, "vote-a", event("vote-expiring-start", "vote-a", "plan.quota_reset_vote_started")); err != nil || execute {
		t.Fatalf("create expiring vote execute = %v, error = %v", execute, err)
	}
	if _, _, err := store.CastQuotaResetVote(ctx, "vote-plan", expiringVote.ID, "vote-b", "support", now.Add(6*time.Minute), event("vote-expired-cast", "vote-b", "plan.quota_reset_vote_passed")); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("cast expired vote error = %v, want conflict", err)
	}
	var expiredStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM quota_reset_votes WHERE id=$1`, expiringVote.ID).Scan(&expiredStatus); err != nil || expiredStatus != "expired" {
		t.Fatalf("expired vote status = %q, error = %v", expiredStatus, err)
	}
}

func TestFixedQuotaUsesCurrentBindingCostsAfterAccountBaseline(t *testing.T) {
	databaseURL := os.Getenv("SHARESUB_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("SHARESUB_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	schema := fmt.Sprintf("sharesub_quota_test_%d", time.Now().UnixNano())
	identifier := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	}()

	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	store := &Store{pool: pool}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	batch := &pgx.Batch{}
	batch.Queue(`INSERT INTO users(id,username,email,password_hash,status,created_at,updated_at) VALUES('quota-owner','quota-owner','quota-owner@example.com','hash','active',$1,$1)`, now)
	batch.Queue(`INSERT INTO users(id,username,email,password_hash,status,created_at,updated_at) VALUES('quota-member','quota-member','quota-member@example.com','hash','active',$1,$1)`, now)
	batch.Queue(`INSERT INTO openai_accounts(id,owner_user_id,name,email,chatgpt_account_id,plan_type,access_token_ciphertext,refresh_token_ciphertext,token_expires_at,status,created_at,updated_at) VALUES('quota-account','quota-owner','额度测试账号','quota@example.com','quota-chatgpt','plus',$2,$3,$4,'active',$1,$1)`, now, []byte("access"), []byte("refresh"), now.Add(time.Hour))
	batch.Queue(`INSERT INTO shared_plans(id,owner_user_id,account_id,name,status,visibility,allocation_mode,account_binding_generation,account_bound_at,created_at,updated_at) VALUES('quota-plan','quota-owner','quota-account','固定额度测试','active','private','fixed',1,$1,$1,$1)`, now)
	batch.Queue(`INSERT INTO plan_members(id,plan_id,user_id,role,status,share_basis_points,created_at,updated_at) VALUES('quota-owner-member','quota-plan','quota-owner','owner','active',3000,$1,$1)`, now)
	batch.Queue(`INSERT INTO plan_members(id,plan_id,user_id,role,status,share_basis_points,created_at,updated_at) VALUES('quota-member-member','quota-plan','quota-member','member','active',1100,$1,$1)`, now)
	batch.Queue(`INSERT INTO api_keys(id,user_id,name,key_prefix,key_hash,key_ciphertext,strategy,status,created_at,updated_at) VALUES('quota-key','quota-owner','额度测试 Key','sk-sharesub-quota',$2,$3,'balanced','active',$1,$1)`, now, []byte("quota-hash"), []byte("ciphertext"))
	batch.Queue(`INSERT INTO api_key_plans(api_key_id,plan_id,priority,enabled) VALUES('quota-key','quota-plan',1,true)`)
	batch.Queue(`INSERT INTO account_quota_snapshots(account_id,window_type,window_start,reset_at,used_micros,updated_at) VALUES('quota-account','5h',$1,$2,40000000,$3)`, now.Add(-time.Hour), now.Add(4*time.Hour), now)
	batch.Queue(`INSERT INTO account_quota_snapshots(account_id,window_type,window_start,reset_at,used_micros,updated_at) VALUES('quota-account','7d',$1,$2,20000000,$3)`, now.Add(-24*time.Hour), now.Add(6*24*time.Hour), now)
	batch.Queue(`INSERT INTO plan_account_quota_baselines(plan_id,account_id,account_binding_generation,window_type,window_start,reset_at,baseline_used_micros,accounting_started_at,updated_at) VALUES('quota-plan','quota-account',1,'5h',$1,$2,40000000,$3,$3)`, now.Add(-time.Hour), now.Add(4*time.Hour), now)
	batch.Queue(`INSERT INTO plan_account_quota_baselines(plan_id,account_id,account_binding_generation,window_type,window_start,reset_at,baseline_used_micros,accounting_started_at,updated_at) VALUES('quota-plan','quota-account',1,'7d',$1,$2,20000000,$3,$3)`, now.Add(-24*time.Hour), now.Add(6*24*time.Hour), now)
	if err := pool.SendBatch(ctx, batch).Close(); err != nil {
		t.Fatal(err)
	}

	for _, metric := range []domain.GatewayMetric{
		{RequestID: "quota-owner-request", APIKeyID: "quota-key", PlanID: "quota-plan", AccountID: "quota-account", MemberID: "quota-owner-member", AccountBindingGeneration: 1, Model: "gpt-5.6-sol", RequestedModel: "gpt-5.6-sol", UpstreamModel: "gpt-5.6-sol", BillingModel: "gpt-5.6-sol", StatusCode: http.StatusOK, AccountCostMicros: 300, CreatedAt: now},
		{RequestID: "quota-member-request", APIKeyID: "quota-key", PlanID: "quota-plan", AccountID: "quota-account", MemberID: "quota-member-member", AccountBindingGeneration: 1, Model: "gpt-5.6-sol", RequestedModel: "gpt-5.6-sol", UpstreamModel: "gpt-5.6-sol", BillingModel: "gpt-5.6-sol", StatusCode: http.StatusOK, AccountCostMicros: 100, CreatedAt: now},
	} {
		if err := store.RecordGatewayMetric(ctx, metric); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RecordAccountQuotaSignals(ctx, "quota-plan", "quota-account", 1, []domain.QuotaSignal{{
		WindowType: domain.Window5H, WindowStart: now.Add(-time.Hour), ResetAt: now.Add(4 * time.Hour), AccountUsedMicros: 80_000_000,
	}}, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	var baseline, current, ownerCost, totalCost int64
	if err := pool.QueryRow(ctx, `
		SELECT b.baseline_used_micros,q.used_micros,
			COALESCE(sum(g.estimated_cost_micros) FILTER (WHERE g.member_id='quota-owner-member'),0),
			COALESCE(sum(g.estimated_cost_micros),0)
		FROM account_quota_snapshots q
		JOIN plan_account_quota_baselines b ON b.account_id=q.account_id AND b.window_type=q.window_type AND b.window_start=q.window_start
		LEFT JOIN gateway_request_metrics g ON g.plan_id='quota-plan' AND g.account_id=q.account_id
			AND g.created_at>=q.window_start AND g.created_at<q.reset_at
		WHERE q.account_id='quota-account' AND q.window_type='5h'
		GROUP BY b.baseline_used_micros,q.used_micros`).Scan(&baseline, &current, &ownerCost, &totalCost); err != nil {
		t.Fatal(err)
	}
	if baseline != 40_000_000 || current != 80_000_000 || ownerCost != 300 || totalCost != 400 {
		t.Fatalf("fixed quota inputs = baseline %d current %d owner cost %d total cost %d", baseline, current, ownerCost, totalCost)
	}

	quotaCalculationAt := now.Add(3 * time.Second)
	if err := store.RecordGatewayMetric(ctx, domain.GatewayMetric{
		RequestID:                "quota-future-request",
		APIKeyID:                 "quota-key",
		PlanID:                   "quota-plan",
		AccountID:                "quota-account",
		MemberID:                 "quota-member-member",
		AccountBindingGeneration: 1,
		Model:                    "gpt-5.6-sol",
		RequestedModel:           "gpt-5.6-sol",
		UpstreamModel:            "gpt-5.6-sol",
		BillingModel:             "gpt-5.6-sol",
		StatusCode:               http.StatusOK,
		AccountCostMicros:        10_000,
		CreatedAt:                quotaCalculationAt.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if exhausted, err := store.MemberQuotaExhausted(ctx, "quota-owner-member", "quota-plan", "quota-account", 1, 3000, quotaCalculationAt); err != nil || !exhausted {
		t.Fatalf("owner fixed quota exhausted = %v, %v", exhausted, err)
	}
	if exhausted, err := store.MemberQuotaExhausted(ctx, "quota-member-member", "quota-plan", "quota-account", 1, 1100, quotaCalculationAt); err != nil || exhausted {
		t.Fatalf("member fixed quota exhausted = %v, %v", exhausted, err)
	}

	routes, err := store.ResolveGatewayRoutes(ctx, []byte("quota-hash"), quotaCalculationAt)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes.Candidates) != 1 || routes.Candidates[0].UsageMicros != 30_000_000 {
		t.Fatalf("fixed route estimated quota usage = %+v", routes.Candidates)
	}

	detail, err := store.PlanDetail(ctx, "quota-plan", "quota-owner", now.Truncate(24*time.Hour), quotaCalculationAt)
	if err != nil {
		t.Fatal(err)
	}
	memberUsage := make(map[string]int64)
	for _, memberQuota := range detail.Insights.MemberQuotas {
		for _, window := range memberQuota.Windows {
			if window.WindowType == domain.Window5H {
				memberUsage[memberQuota.MemberID] = window.UsedMicros
			}
		}
	}
	if memberUsage["quota-owner-member"] != 30_000_000 || memberUsage["quota-member-member"] != 10_000_000 {
		t.Fatalf("displayed fixed quota usage = %+v", memberUsage)
	}

	t.Run("natural window starts from zero baseline", func(t *testing.T) {
		windowStart := now.Add(4 * time.Hour)
		resetAt := windowStart.Add(5 * time.Hour)
		observedAt := windowStart.Add(time.Minute)
		if err := store.RecordAccountQuotaSignals(ctx, "quota-plan", "quota-account", 1, []domain.QuotaSignal{{
			WindowType: domain.Window5H, WindowStart: windowStart, ResetAt: resetAt, AccountUsedMicros: 2_000_000,
		}}, observedAt); err != nil {
			t.Fatal(err)
		}

		var baseline int64
		var storedWindowStart, storedResetAt, accountingStartedAt time.Time
		if err := pool.QueryRow(ctx, `
			SELECT baseline_used_micros,window_start,reset_at,accounting_started_at
			FROM plan_account_quota_baselines
			WHERE plan_id='quota-plan' AND account_binding_generation=1 AND window_type='5h'`).Scan(
			&baseline, &storedWindowStart, &storedResetAt, &accountingStartedAt,
		); err != nil {
			t.Fatal(err)
		}
		if baseline != 0 || !storedWindowStart.Equal(windowStart) || !storedResetAt.Equal(resetAt) || !accountingStartedAt.Equal(windowStart) {
			t.Fatalf("natural-window baseline = %d, window = %s..%s, accounting started = %s", baseline, storedWindowStart, storedResetAt, accountingStartedAt)
		}
	})
	t.Run("member USD limit follows weekly window", func(t *testing.T) {
		for _, member := range detail.Members {
			if member.USDLimitMicros != nil {
				t.Fatalf("new member limit = %v, want unlimited", member.USDLimitMicros)
			}
		}
		for index, test := range []struct {
			limit     int64
			exhausted bool
		}{
			{0, false}, {101, false}, {100, true}, {99, true}, {200, false}, {0, false},
		} {
			var limit *int64
			if test.limit != 0 {
				limit = &test.limit
			}
			event := domain.AuditEvent{ID: fmt.Sprintf("usd-limit-%d", index), ActorUserID: "quota-owner", Action: "member.share_updated", ResourceType: "plan", ResourceID: "quota-plan", Metadata: json.RawMessage(`{}`), CreatedAt: now}
			member, err := store.UpdateMemberShare(ctx, "quota-plan", "quota-owner", "quota-member-member", 1100, limit, event)
			if err != nil || member.ShareBasisPoints != 1100 || (member.USDLimitMicros == nil) != (limit == nil) {
				t.Fatalf("update USD limit = %+v, %v", member, err)
			}
			exhausted, err := store.MemberQuotaExhausted(ctx, member.ID, "quota-plan", "quota-account", 1, 1100, quotaCalculationAt)
			if err != nil || exhausted != test.exhausted {
				t.Fatalf("limit %d: exhausted = %v, %v", test.limit, exhausted, err)
			}
		}
		limit := int64(100)
		event := domain.AuditEvent{ID: "usd-owner-cap", ActorUserID: "quota-owner", Action: "member.share_updated", ResourceType: "plan", ResourceID: "quota-plan", Metadata: json.RawMessage(`{}`), CreatedAt: now}
		if _, err := store.UpdateMemberShare(ctx, "quota-plan", "quota-member", "quota-owner-member", 3000, &limit, event); !errors.Is(err, domain.ErrForbidden) {
			t.Fatalf("non-owner limit update = %v", err)
		}
		if _, err := store.UpdateMemberShare(ctx, "quota-plan", "quota-owner", "quota-owner-member", 3000, &limit, event); err != nil {
			t.Fatal(err)
		}
		routes, err := store.ResolveGatewayRoutes(ctx, []byte("quota-hash"), quotaCalculationAt)
		if err != nil || len(routes.Candidates) != 1 || routes.Candidates[0].Member.USDLimitMicros == nil || *routes.Candidates[0].Member.USDLimitMicros != limit {
			t.Fatalf("route USD limit = %+v, %v", routes, err)
		}
		updatedDetail, err := store.PlanDetail(ctx, "quota-plan", "quota-owner", now.Truncate(24*time.Hour), quotaCalculationAt)
		if err != nil || updatedDetail.Members[0].USDLimitMicros == nil || *updatedDetail.Members[0].USDLimitMicros != limit {
			t.Fatalf("displayed USD limit = %+v, %v", updatedDetail.Members, err)
		}
		if exhausted, err := store.MemberQuotaExhausted(ctx, "quota-owner-member", "quota-plan", "quota-account", 1, 10000, now.Add(5*time.Hour)); err != nil || !exhausted {
			t.Fatalf("five-hour reset must not clear USD usage: %v, %v", exhausted, err)
		}
		if exhausted, err := store.MemberQuotaExhausted(ctx, "quota-owner-member", "quota-plan", "quota-account", 2, 10000, quotaCalculationAt); err != nil || exhausted {
			t.Fatalf("different binding must not inherit usage: %v, %v", exhausted, err)
		}
		t.Run("official reset with unchanged weekly window", func(t *testing.T) {
			resetAt := now.Add(5*time.Hour + time.Minute)
			if err := store.RecordQuotaResetSignals(ctx, "quota-plan", "quota-account", 1, []domain.QuotaSignal{{
				WindowType: domain.Window7D, WindowStart: now.Add(-24 * time.Hour), ResetAt: now.Add(6 * 24 * time.Hour), AccountUsedMicros: 0,
			}}, resetAt); err != nil {
				t.Fatal(err)
			}
			if exhausted, err := store.MemberQuotaExhausted(ctx, "quota-owner-member", "quota-plan", "quota-account", 1, 10000, resetAt); err != nil || exhausted {
				t.Fatalf("official reset must exclude pre-reset USD usage: %v, %v", exhausted, err)
			}
			for index, cost := range []int64{60, 40} {
				createdAt := resetAt.Add(time.Duration(index) * time.Second)
				if err := store.RecordGatewayMetric(ctx, domain.GatewayMetric{
					RequestID: fmt.Sprintf("usd-after-reset-%d", index), APIKeyID: "quota-key",
					PlanID: "quota-plan", AccountID: "quota-account", MemberID: "quota-owner-member", AccountBindingGeneration: 1,
					Model: "gpt-5.6-sol", RequestedModel: "gpt-5.6-sol", UpstreamModel: "gpt-5.6-sol", BillingModel: "gpt-5.6-sol",
					StatusCode: http.StatusOK, AccountCostMicros: cost, CreatedAt: createdAt,
				}); err != nil {
					t.Fatal(err)
				}
				if exhausted, err := store.MemberQuotaExhausted(ctx, "quota-owner-member", "quota-plan", "quota-account", 1, 10000, createdAt.Add(time.Second)); err != nil || exhausted != (index == 1) {
					t.Fatalf("post-reset USD usage at request %d: exhausted=%v, error=%v", index, exhausted, err)
				}
			}
		})
		windowStart := now.Add(6 * 24 * time.Hour)
		if err := store.RecordAccountQuotaSignals(ctx, "quota-plan", "quota-account", 1, []domain.QuotaSignal{{WindowType: domain.Window7D, WindowStart: windowStart, ResetAt: windowStart.Add(7 * 24 * time.Hour), AccountUsedMicros: 0}}, windowStart); err != nil {
			t.Fatal(err)
		}
		if exhausted, err := store.MemberQuotaExhausted(ctx, "quota-owner-member", "quota-plan", "quota-account", 1, 10000, windowStart.Add(time.Second)); err != nil || exhausted {
			t.Fatalf("weekly reset must clear USD usage: %v, %v", exhausted, err)
		}
	})

}

func TestQuotaResetSignalsRequireWeeklyAndRemainAtomic(t *testing.T) {
	databaseURL := os.Getenv("SHARESUB_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("SHARESUB_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	schema := fmt.Sprintf("sharesub_reset_test_%d", time.Now().UnixNano())
	identifier := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	}()

	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	store := &Store{pool: pool}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	initial := []domain.QuotaSignal{
		{WindowType: domain.Window5H, WindowStart: now.Add(-time.Hour), ResetAt: now.Add(4 * time.Hour), AccountUsedMicros: 81_000_000},
		{WindowType: domain.Window7D, WindowStart: now.Add(-24 * time.Hour), ResetAt: now.Add(6 * 24 * time.Hour), AccountUsedMicros: 73_000_000},
	}
	batch := &pgx.Batch{}
	batch.Queue(`INSERT INTO users(id,username,email,password_hash,status,created_at,updated_at) VALUES('reset-owner','reset-owner','reset-owner@example.com','hash','active',$1,$1)`, now)
	batch.Queue(`INSERT INTO openai_accounts(id,owner_user_id,name,email,chatgpt_account_id,plan_type,access_token_ciphertext,refresh_token_ciphertext,token_expires_at,status,created_at,updated_at) VALUES('reset-account','reset-owner','Reset account','reset@example.com','reset-chatgpt','plus',$2,$3,$4,'active',$1,$1)`, now, []byte("access"), []byte("refresh"), now.Add(time.Hour))
	batch.Queue(`INSERT INTO shared_plans(id,owner_user_id,account_id,name,status,visibility,allocation_mode,account_binding_generation,account_bound_at,created_at,updated_at) VALUES('reset-plan','reset-owner','reset-account','Reset plan','active','private','fixed',1,$1,$1,$1)`, now)
	for _, signal := range initial {
		batch.Queue(`INSERT INTO account_quota_snapshots(account_id,window_type,window_start,reset_at,used_micros,updated_at) VALUES('reset-account',$1,$2,$3,$4,$5)`, signal.WindowType, signal.WindowStart, signal.ResetAt, signal.AccountUsedMicros, now)
		batch.Queue(`INSERT INTO plan_account_quota_baselines(plan_id,account_id,account_binding_generation,window_type,window_start,reset_at,baseline_used_micros,accounting_started_at,updated_at) VALUES('reset-plan','reset-account',1,$1,$2,$3,$4,$5,$5)`, signal.WindowType, signal.WindowStart, signal.ResetAt, signal.AccountUsedMicros, now)
	}
	if err := pool.SendBatch(ctx, batch).Close(); err != nil {
		t.Fatal(err)
	}

	assertState := func(want5H, want7D int64, wantAccountingStartedAt time.Time) {
		t.Helper()
		rows, err := pool.Query(ctx, `
			SELECT q.window_type,q.used_micros,b.baseline_used_micros,b.accounting_started_at
			FROM account_quota_snapshots q
			JOIN plan_account_quota_baselines b ON b.plan_id='reset-plan' AND b.account_id=q.account_id AND b.window_type=q.window_type
			WHERE q.account_id='reset-account' ORDER BY q.window_type`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := make(map[string]int64)
		for rows.Next() {
			var window string
			var snapshot, baseline int64
			var accountingStartedAt time.Time
			if err := rows.Scan(&window, &snapshot, &baseline, &accountingStartedAt); err != nil {
				t.Fatal(err)
			}
			if snapshot != baseline {
				t.Fatalf("%s snapshot/baseline = %d/%d", window, snapshot, baseline)
			}
			if !accountingStartedAt.Equal(wantAccountingStartedAt) {
				t.Fatalf("%s accounting_started_at = %s, want %s", window, accountingStartedAt, wantAccountingStartedAt)
			}
			got[window] = snapshot
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if got[domain.Window5H] != want5H || got[domain.Window7D] != want7D || len(got) != 2 {
			t.Fatalf("reset state = %+v, want 5h=%d 7d=%d", got, want5H, want7D)
		}
	}

	for _, invalid := range [][]domain.QuotaSignal{
		{initial[0]},
		{initial[0], initial[0]},
		{initial[0], {WindowType: "30d", WindowStart: now, ResetAt: now.Add(30 * 24 * time.Hour)}},
	} {
		if err := store.RecordQuotaResetSignals(ctx, "reset-plan", "reset-account", 1, invalid, now.Add(time.Minute)); err != domain.ErrInvalidInput {
			t.Fatalf("invalid reset error = %v, want invalid input", err)
		}
		assertState(81_000_000, 73_000_000, now)
	}

	resetAt := now.Add(2 * time.Minute)
	valid := []domain.QuotaSignal{
		{WindowType: domain.Window7D, WindowStart: resetAt.Add(-24 * time.Hour), ResetAt: resetAt.Add(6 * 24 * time.Hour), AccountUsedMicros: 19_000_000},
		{WindowType: domain.Window5H, WindowStart: resetAt.Add(-time.Hour), ResetAt: resetAt.Add(4 * time.Hour), AccountUsedMicros: 7_000_000},
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE account_quota_snapshots ADD CONSTRAINT reject_reset_7d CHECK (window_type <> '7d' OR used_micros <> 19000000)`); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordQuotaResetSignals(ctx, "reset-plan", "reset-account", 1, valid, resetAt); err == nil {
		t.Fatal("reset unexpectedly committed after the second window failed")
	}
	assertState(81_000_000, 73_000_000, now)
	if _, err := pool.Exec(ctx, `ALTER TABLE account_quota_snapshots DROP CONSTRAINT reject_reset_7d`); err != nil {
		t.Fatal(err)
	}

	if err := store.RecordQuotaResetSignals(ctx, "reset-plan", "reset-account", 1, valid, resetAt); err != nil {
		t.Fatal(err)
	}
	assertState(7_000_000, 19_000_000, resetAt)

	weeklyOnlyAt := resetAt.Add(time.Minute)
	weeklyOnly := []domain.QuotaSignal{{
		WindowType: domain.Window7D, WindowStart: weeklyOnlyAt.Add(-24 * time.Hour),
		ResetAt: weeklyOnlyAt.Add(6 * 24 * time.Hour), AccountUsedMicros: 11_000_000,
	}}
	if err := store.RecordQuotaResetSignals(ctx, "reset-plan", "reset-account", 1, weeklyOnly, weeklyOnlyAt); err != nil {
		t.Fatal(err)
	}
	var fiveHourSnapshots, fiveHourBaselines int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM account_quota_snapshots WHERE account_id='reset-account' AND window_type='5h'`).Scan(&fiveHourSnapshots); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM plan_account_quota_baselines WHERE account_id='reset-account' AND window_type='5h'`).Scan(&fiveHourBaselines); err != nil {
		t.Fatal(err)
	}
	if fiveHourSnapshots != 0 || fiveHourBaselines != 0 {
		t.Fatalf("weekly-only reset retained 5h state: snapshots=%d baselines=%d", fiveHourSnapshots, fiveHourBaselines)
	}
	var weeklySnapshot, weeklyBaseline int64
	if err := pool.QueryRow(ctx, `
		SELECT q.used_micros,b.baseline_used_micros
		FROM account_quota_snapshots q
		JOIN plan_account_quota_baselines b ON b.plan_id='reset-plan' AND b.account_id=q.account_id AND b.window_type=q.window_type
		WHERE q.account_id='reset-account' AND q.window_type='7d'`).Scan(&weeklySnapshot, &weeklyBaseline); err != nil {
		t.Fatal(err)
	}
	if weeklySnapshot != 11_000_000 || weeklyBaseline != 11_000_000 {
		t.Fatalf("weekly-only reset state = %d/%d, want 11000000/11000000", weeklySnapshot, weeklyBaseline)
	}
}
