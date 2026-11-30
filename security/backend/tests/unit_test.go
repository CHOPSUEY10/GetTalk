package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gettalk/security/backend/internal/collector/firewall"
	"github.com/gettalk/security/backend/internal/collector/nginx"
	"github.com/gettalk/security/backend/internal/collector/pm2"
	"github.com/gettalk/security/backend/internal/config"
	"github.com/gettalk/security/backend/internal/detection"
	"github.com/gettalk/security/backend/internal/handler"
	"github.com/gettalk/security/backend/internal/middleware"
	"github.com/gettalk/security/backend/internal/models"
	"github.com/gettalk/security/backend/internal/repository"
	"github.com/gettalk/security/backend/internal/service"
)

type sentEmail struct {
	To      string
	Subject string
	Body    string
}

type mockEmailSender struct {
	mu     sync.Mutex
	emails []sentEmail
	err    error
}

func (m *mockEmailSender) SendEmail(_ context.Context, to, subject, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.emails = append(m.emails, sentEmail{To: to, Subject: subject, Body: body})
	return nil
}

func (m *mockEmailSender) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.emails)
}

func (m *mockEmailSender) Last() sentEmail {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.emails) == 0 {
		return sentEmail{}
	}
	return m.emails[len(m.emails)-1]
}

type testSink struct {
	events  []models.TelemetryEvent
	metrics []models.SystemMetric
}

func (s *testSink) EmitEvent(ev models.TelemetryEvent) bool {
	s.events = append(s.events, ev)
	return true
}

func (s *testSink) EmitMetric(m models.SystemMetric) bool {
	s.metrics = append(s.metrics, m)
	return true
}

func TestFirewallLogParsingAndDeduplication(t *testing.T) {
	now := time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC)
	line := "2026-11-18T09:00:00+00:00 host kernel: FINAL_REJECT: IN=eth0 OUT= MAC=00:11:22 SRC=203.0.113.45 DST=198.51.100.10 LEN=60 TOS=0x00 PREC=0x00 TTL=52 ID=12345 DF PROTO=TCP SPT=54321 DPT=22 WINDOW=29200 RES=0x00 SYN URGP=0"

	parsed := firewall.ParseFirewallLine(line, now, 5)
	if parsed == nil {
		t.Fatal("expected firewall line to be parsed, got nil")
	}
	if parsed.Action != "REJECT" || parsed.EventType != "connection_reject" {
		t.Fatalf("unexpected action/eventType: %s / %s", parsed.Action, parsed.EventType)
	}
	if parsed.SourceIP != "203.0.113.45" || parsed.DestinationIP != "198.51.100.10" {
		t.Fatalf("unexpected IPs: src=%s dst=%s", parsed.SourceIP, parsed.DestinationIP)
	}
	if parsed.SourcePort != 54321 || parsed.DestinationPort != 22 || parsed.Protocol != "TCP" {
		t.Fatalf("unexpected ports/proto: spt=%d dpt=%d proto=%s", parsed.SourcePort, parsed.DestinationPort, parsed.Protocol)
	}

	col := firewall.NewCollector(config.FirewalldConfig{Enabled: true, DedupWindowSeconds: 5}, nil)
	sink := &testSink{}

	if !col.ProcessLine(line, now, sink) {
		t.Fatal("expected first firewall line to be processed")
	}
	if col.ProcessLine(line, now.Add(time.Second), sink) {
		t.Fatal("expected duplicate firewall line within dedup window to be ignored")
	}
	if len(sink.events) != 1 {
		t.Fatalf("expected 1 emitted event, got %d", len(sink.events))
	}
}

func TestNginxJSONAndErrorLogParsing(t *testing.T) {
	now := time.Date(2026, 11, 18, 9, 5, 0, 0, time.UTC)
	trusted := map[string]bool{"127.0.0.1": true}

	jsonLine := `{"timestamp":"2026-11-18T09:05:00Z","remote_addr":"127.0.0.1","x_forwarded_for":"198.51.100.77","host":"api.38-9-47-209.sslip.io","request_method":"POST","request_uri":"/api/auth/login?token=secret123","status":401,"body_bytes_sent":128,"request_time":0.045,"upstream_response_time":"0.041","http_user_agent":"Mozilla/5.0"}`
	parsed, err := nginx.ParseAccessLogLine(jsonLine, trusted, true, now)
	if err != nil || parsed == nil {
		t.Fatalf("failed to parse nginx json line: %v", err)
	}
	if parsed.SourceIP != "198.51.100.77" || !parsed.TrustedProxyVerified {
		t.Fatalf("expected X-Forwarded-For IP 198.51.100.77 with trusted proxy verified, got %s (%v)", parsed.SourceIP, parsed.TrustedProxyVerified)
	}
	if parsed.Endpoint != "/api/auth/login?token=[REDACTED]" {
		t.Fatalf("expected sensitive query param to be redacted, got %s", parsed.Endpoint)
	}
	if parsed.RequestDurationMs != 45.0 || parsed.UpstreamDurationMs != 41.0 {
		t.Fatalf("unexpected duration conversions: req=%v up=%v", parsed.RequestDurationMs, parsed.UpstreamDurationMs)
	}

	// Untrusted proxy must NOT spoof SourceIP via X-Forwarded-For
	untrustedLine := `{"timestamp":"2026-11-18T09:05:00Z","remote_addr":"192.0.2.99","x_forwarded_for":"10.0.0.1","request_method":"GET","request_uri":"/../../etc/passwd","status":404,"request_time":0.01}`
	untrustedParsed, err := nginx.ParseAccessLogLine(untrustedLine, trusted, true, now)
	if err != nil || untrustedParsed == nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if untrustedParsed.SourceIP != "192.0.2.99" || untrustedParsed.TrustedProxyVerified {
		t.Fatalf("expected untrusted proxy remote_addr 192.0.2.99 and verified=false, got %s (%v)", untrustedParsed.SourceIP, untrustedParsed.TrustedProxyVerified)
	}
	if !untrustedParsed.SuspiciousIndicator {
		t.Fatal("expected path traversal URI to flag SuspiciousIndicator")
	}

	errLine := `2026/11/18 09:05:00 [error] 1024#1024: *99 connect() failed (111: Connection refused) while connecting to upstream, client: 198.51.100.88, server: api.gettalk.example`
	parsedErr := nginx.ParseErrorLogLine(errLine, now)
	if parsedErr == nil || parsedErr.ClientIP != "198.51.100.88" || parsedErr.Level != "error" {
		t.Fatalf("unexpected parsed nginx error log: %+v", parsedErr)
	}
}

func TestPM2JListParsingAndMetricNormalization(t *testing.T) {
	now := time.Date(2026, 11, 18, 9, 10, 0, 0, time.UTC)
	uptimeEpoch := now.Add(-2 * time.Hour).UnixMilli()
	raw := []byte(`[
		{
			"name": "gettalk-backend",
			"pid": 4321,
			"pm_id": 0,
			"monit": { "memory": 268435456, "cpu": 84.5 },
			"pm2_env": {
				"status": "online",
				"restart_time": 4,
				"pm_uptime": ` + "1794992400000" + `,
				"instances": 2,
				"exec_mode": "cluster_mode"
			}
		}
	]`)
	_ = uptimeEpoch

	summaries, err := pm2.ParsePM2JList(raw, now)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("failed to parse pm2 jlist: %v", err)
	}
	proc := summaries[0]
	if proc.Name != "gettalk-backend" || proc.PID != 4321 || proc.CPUPercent != 84.5 || proc.MemoryBytes != 268435456 || proc.RestartCount != 4 {
		t.Fatalf("unexpected PM2 process summary: %+v", proc)
	}
}

func TestIDSDetectionRulesThresholdCorrelationAndDeduplication(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 18, 9, 15, 0, 0, time.UTC)

	rules := []models.DetectionRule{
		{
			ID: "NET-001", RuleName: "Repeated Firewall Rejection", RuleType: "threshold",
			Threshold: 5, TimeWindow: 60, Severity: models.SeverityMedium, Enabled: true,
			Configuration: map[string]interface{}{"source": "firewalld", "event_types": []string{"connection_reject", "packet_drop"}},
		},
		{
			ID: "NET-002", RuleName: "Port Scanning Indicators", RuleType: "distinct_count",
			Threshold: 4, TimeWindow: 60, Severity: models.SeverityHigh, Enabled: true,
			Configuration: map[string]interface{}{"source": "firewalld", "distinct_field": "destination_port"},
		},
		{
			ID: "WEB-003", RuleName: "Suspicious Request Patterns", RuleType: "signature",
			Threshold: 1, TimeWindow: 60, Severity: models.SeverityHigh, Enabled: true,
			Configuration: map[string]interface{}{"source": "nginx", "signatures": []string{"../", "/etc/passwd"}},
		},
		{
			ID: "APP-001", RuleName: "High CPU Usage", RuleType: "metric_sustained",
			Threshold: 80, TimeWindow: 300, Severity: models.SeverityMedium, Enabled: true,
			Configuration: map[string]interface{}{"source": "pm2", "metric_name": "cpu_percent", "min_samples": 2},
		},
		{
			ID: "COR-001", RuleName: "Cross-Layer Suspicious Activity", RuleType: "correlation",
			Threshold: 2, TimeWindow: 300, Severity: models.SeverityCritical, Enabled: true,
			Configuration: map[string]interface{}{"required_sources": []string{"firewalld", "nginx"}},
		},
	}

	repo := repository.NewMemoryRepository(rules)
	attackerIP := "203.0.113.200"

	// Ingest 5 firewall events across 4 distinct ports from attackerIP
	ports := []int{21, 22, 23, 3389, 22}
	fwEvents := make([]models.TelemetryEvent, 0, len(ports))
	for i, p := range ports {
		fwEvents = append(fwEvents, models.TelemetryEvent{
			Source:     models.SourceFirewalld,
			EventType:  "connection_reject",
			SourceIP:   attackerIP,
			Severity:   models.SeverityLow,
			OccurredAt: now.Add(-time.Duration(i*5) * time.Second),
			EventData:  map[string]interface{}{"destination_port": p, "protocol": "TCP"},
		})
	}
	// Ingest 1 suspicious web probe from the same verified attackerIP
	fwEvents = append(fwEvents, models.TelemetryEvent{
		Source:     models.SourceNginx,
		EventType:  "http_request",
		SourceIP:   attackerIP,
		Severity:   models.SeverityHigh,
		OccurredAt: now.Add(-3 * time.Second),
		EventData: map[string]interface{}{
			"endpoint":               "/../../etc/passwd",
			"status_code":            404,
			"trusted_proxy_verified": true,
			"suspicious_indicator":   true,
			"matched_signature":      "../",
		},
	})
	if err := repo.SaveEventsBatch(ctx, fwEvents); err != nil {
		t.Fatalf("SaveEventsBatch failed: %v", err)
	}

	// Ingest 2 high CPU samples for PM2
	_ = repo.SaveMetricsBatch(ctx, []models.SystemMetric{
		{Source: models.SourcePM2, MetricName: "cpu_percent", MetricValue: 88.2, Labels: map[string]interface{}{"process_name": "gettalk-api"}, RecordedAt: now.Add(-20 * time.Second)},
		{Source: models.SourcePM2, MetricName: "cpu_percent", MetricValue: 91.4, Labels: map[string]interface{}{"process_name": "gettalk-api"}, RecordedAt: now.Add(-10 * time.Second)},
	})

	engine := detection.NewEngine(config.DetectionConfig{
		Enabled:              true,
		DedupCooldownSeconds: 300,
		PassiveModeOnly:      true,
	}, repo, nil, nil)

	alerts, err := engine.EvaluateCycle(ctx, now)
	if err != nil {
		t.Fatalf("EvaluateCycle failed: %v", err)
	}

	triggeredRules := make(map[string]bool)
	for _, a := range alerts {
		triggeredRules[a.RuleID] = true
	}

	for _, expected := range []string{"NET-001", "NET-002", "WEB-003", "APP-001", "COR-001"} {
		if !triggeredRules[expected] {
			t.Errorf("expected rule %s to trigger an alert, but it did not (triggered: %v)", expected, triggeredRules)
		}
	}

	// Re-evaluating within cooldown window must deduplicate rather than create duplicate open alert rows
	_, _ = engine.EvaluateCycle(ctx, now.Add(10*time.Second))
	page, _ := repo.ListAlerts(ctx, models.EventFilter{Limit: 50})
	if page.Total != 5 {
		t.Fatalf("expected alert deduplication to keep exactly 5 alerts, got %d", page.Total)
	}
}

func TestSeverityFilterLogic(t *testing.T) {
	cases := []struct {
		severity       string
		expectCritical bool
		expectAlert    bool
	}{
		{"low", false, false},
		{"LOW", false, false},
		{"medium", false, false},
		{"Medium", false, false},
		{"high", false, true},
		{"HIGH", false, true},
		{"  HiGh  ", false, true},
		{"info", false, false},
		{"", false, false},
		{"critical", true, true},
		{"CRITICAL", true, true},
		{"Critical", true, true},
		{"  CrItIcAl  ", true, true},
	}

	for _, tc := range cases {
		gotCrit := service.IsCriticalSeverity(tc.severity)
		if gotCrit != tc.expectCritical {
			t.Errorf("IsCriticalSeverity(%q) = %v; expected %v", tc.severity, gotCrit, tc.expectCritical)
		}
		gotAlert := service.IsHighOrCriticalSeverity(tc.severity)
		if gotAlert != tc.expectAlert {
			t.Errorf("IsHighOrCriticalSeverity(%q) = %v; expected %v", tc.severity, gotAlert, tc.expectAlert)
		}
	}

	// Verify NotificationService triggers email for both HIGH and CRITICAL severities, and ignores info/low/medium
	mockRedis := service.NewMemoryRedisClient()
	mockMailer := &mockEmailSender{}
	notifSvc := service.NewNotificationService(
		config.NotificationConfig{Enabled: true, SecAdminEmail: "secadmin@gettalk.example"},
		config.RedisConfig{CooldownPrefix: "siem:alert:cooldown:", CooldownTTLSeconds: 60},
		mockRedis,
		mockMailer,
		nil,
	)

	for i, sev := range []string{"info", "low", "medium", "high", "CRITICAL"} {
		ev := models.TelemetryEvent{
			ID:         "evt-" + strings.ToLower(sev),
			Source:     models.SourceSIEM,
			EventType:  "test_event",
			SourceIP:   fmt.Sprintf("198.51.100.%d", 10+i),
			Severity:   sev,
			OccurredAt: time.Now().UTC(),
		}
		triggered := notifSvc.NotifyCriticalEventAsync(ev, "Unit test severity filter "+sev)
		expectTriggered := strings.EqualFold(sev, "critical") || strings.EqualFold(sev, "high")
		if expectTriggered && !triggered {
			t.Fatalf("expected %s event to trigger notification", sev)
		}
		if !expectTriggered && triggered {
			t.Fatalf("expected non-high/critical severity %q NOT to trigger notification", sev)
		}
	}

	notifSvc.WaitPending(2 * time.Second)
	if mockMailer.Count() != 2 {
		t.Fatalf("expected exactly 2 emails sent (for high and critical severities), got %d", mockMailer.Count())
	}
}

func TestKillSwitchMiddlewareLogic(t *testing.T) {
	active := true
	mw := middleware.KillSwitch(func(_ context.Context) bool {
		return active
	})

	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	wrapped := mw(nextHandler)

	// 1. When active (true), middleware allows request through (200 OK)
	req1 := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	rec1 := httptest.NewRecorder()
	wrapped.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200 OK when kill switch is active, got %d", rec1.Code)
	}

	// 2. When inactive (false), middleware blocks request with 503 Service Unavailable
	active = false
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	rec2 := httptest.NewRecorder()
	wrapped.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable when kill switch is inactive, got %d", rec2.Code)
	}
}

func TestAdminKillSwitchHandlerWithMockRedisAndEmail(t *testing.T) {
	ctx := context.Background()
	cfg := config.DefaultConfig()
	repo := repository.NewMemoryRepository(nil)
	authSvc := service.NewAuthService(cfg.Security, repo)
	telemetrySvc := service.NewTelemetryService(cfg, repo, nil, nil, nil)

	mockRedis := service.NewMemoryRedisClient()
	mockMailer := &mockEmailSender{}
	telemetrySvc.SetRedisClient(mockRedis)
	telemetrySvc.SetEmailSender(mockMailer)

	h := handler.NewHandler(cfg, authSvc, telemetrySvc, nil)

	// 1. Disable backend via UpdateKillSwitch handler
	disablePayload, _ := json.Marshal(map[string]interface{}{
		"enabled": false,
		"reason":  "Emergency containment during active incident",
	})
	reqDisable := httptest.NewRequest(http.MethodPost, "/api/v1/admin/kill-switch", bytes.NewReader(disablePayload))
	recDisable := httptest.NewRecorder()
	h.UpdateKillSwitch(recDisable, reqDisable)

	if recDisable.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from UpdateKillSwitch, got %d: %s", recDisable.Code, recDisable.Body.String())
	}

	// Verify Redis state is "false"
	val, err := mockRedis.Get(ctx, cfg.Redis.KillSwitchKey)
	if err != nil || val != "false" {
		t.Fatalf("expected Redis key %s to be 'false', got %q (err=%v)", cfg.Redis.KillSwitchKey, val, err)
	}
	if telemetrySvc.IsBackendEnabled(ctx) {
		t.Fatal("expected IsBackendEnabled to return false after disabling kill switch")
	}

	// Wait for async warning email to secadmin
	telemetrySvc.NotificationService().WaitPending(2 * time.Second)
	if mockMailer.Count() != 1 {
		t.Fatalf("expected 1 warning email sent to secadmin when backend disabled, got %d", mockMailer.Count())
	}
	lastMail := mockMailer.Last()
	if lastMail.To != cfg.Notification.SecAdminEmail || !strings.Contains(lastMail.Subject, "WARNING") {
		t.Fatalf("unexpected kill switch warning email: %+v", lastMail)
	}

	// 2. Re-enable backend via UpdateKillSwitch handler
	enablePayload, _ := json.Marshal(map[string]interface{}{
		"enabled": true,
		"reason":  "Incident resolved",
	})
	reqEnable := httptest.NewRequest(http.MethodPost, "/api/v1/admin/kill-switch", bytes.NewReader(enablePayload))
	recEnable := httptest.NewRecorder()
	h.UpdateKillSwitch(recEnable, reqEnable)

	if recEnable.Code != http.StatusOK {
		t.Fatalf("expected 200 OK when re-enabling kill switch, got %d", recEnable.Code)
	}
	if !telemetrySvc.IsBackendEnabled(ctx) {
		t.Fatal("expected IsBackendEnabled to return true after re-enabling kill switch")
	}

	// Verify audit logs recorded both transitions
	audits, err := repo.ListAuditLogs(ctx, models.EventFilter{Limit: 10})
	if err != nil || audits.Total < 2 {
		t.Fatalf("expected at least 2 audit logs for kill switch transitions, got %d (err=%v)", audits.Total, err)
	}
}

func TestConfigLoadsRedisURLFromBackendEnvProduction(t *testing.T) {
	cfg, err := config.Load("../../configs/telemetry.yaml")
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if strings.TrimSpace(cfg.Redis.URL) == "" {
		t.Fatal("expected cfg.Redis.URL to be loaded from backend/.env.production")
	}
	if !strings.HasPrefix(cfg.Redis.URL, "redis://") && !strings.HasPrefix(cfg.Redis.URL, "rediss://") {
		t.Fatalf("expected cfg.Redis.URL to have redis:// or rediss:// scheme")
	}

	redisClient := service.NewRedisClient(cfg.Redis)
	if _, ok := redisClient.(*service.TCPRedisClient); !ok {
		t.Fatalf("expected NewRedisClient to return *service.TCPRedisClient for REDIS_URL, got %T", redisClient)
	}
}

func TestConfigPortsNotHardcodedInYAMLAndLoadedFromEnv(t *testing.T) {
	rawYAML, err := os.ReadFile("../../configs/telemetry.yaml")
	if err != nil {
		t.Fatalf("failed to read telemetry.yaml: %v", err)
	}
	for _, rawLine := range strings.Split(string(rawYAML), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "#") || trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "port:") || strings.HasPrefix(trimmed, "smtp_port:") {
			t.Fatalf("telemetry.yaml must not hardcode server port or smtp_port, found line: %q", trimmed)
		}
	}

	// Verify YAML cannot override server.port or notification.smtp_port (yaml:"-")
	tmpDir := t.TempDir()
	customYAML := filepath.Join(tmpDir, "telemetry.yaml")
	yamlContent := "server:\n  environment: \"test\"\n  port: 9999\nnotification:\n  enabled: true\n  smtp_port: 2525\n"
	if err := os.WriteFile(customYAML, []byte(yamlContent), 0600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TELEMETRY_ENV", "test")
	t.Setenv("TELEMETRY_PORT", "4250")
	t.Setenv("TELEMETRY_SMTP_PORT", "2465")

	cfg, err := config.Load(customYAML)
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if cfg.Server.Port != 4250 {
		t.Fatalf("expected server.port=4250 from TELEMETRY_PORT env (ignoring YAML 9999), got %d", cfg.Server.Port)
	}
	if cfg.Notification.SMTPPort != 2465 {
		t.Fatalf("expected notification.smtp_port=2465 from TELEMETRY_SMTP_PORT env (ignoring YAML 2525), got %d", cfg.Notification.SMTPPort)
	}
}

func TestClearTelemetryEventsPurgesContaminatedData(t *testing.T) {
	ctx := context.Background()
	repo := repository.NewMemoryRepository(nil)
	now := time.Now().UTC()

	contaminated := []models.TelemetryEvent{
		{
			Source:      models.SourceNginx,
			EventType:   "http_request",
			SourceIP:    "198.51.100.10",
			Severity:    models.SeverityInfo,
			Fingerprint: "fp-contaminated-1",
			OccurredAt:  now,
			EventData:   map[string]interface{}{"endpoint": "/api/v1/events"},
		},
		{
			Source:      models.SourceNginx,
			EventType:   "nginx_error",
			SourceIP:    "198.51.100.10",
			Severity:    models.SeverityMedium,
			Fingerprint: "fp-contaminated-2",
			OccurredAt:  now,
			EventData:   map[string]interface{}{"message": "upstream 127.0.0.1:4100 error"},
		},
	}
	if err := repo.SaveEventsBatch(ctx, contaminated); err != nil {
		t.Fatalf("SaveEventsBatch failed: %v", err)
	}

	removed, err := repo.ClearTelemetryEvents(ctx)
	if err != nil {
		t.Fatalf("ClearTelemetryEvents failed: %v", err)
	}
	if removed != 2 {
		t.Fatalf("expected 2 contaminated events removed, got %d", removed)
	}

	after, err := repo.ListEvents(ctx, models.EventFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListEvents failed: %v", err)
	}
	if after.Total != 0 || len(after.Items) != 0 {
		t.Fatalf("expected telemetry_events to be empty after ClearTelemetryEvents, got total=%d", after.Total)
	}
}

func TestLocalTimezoneParsingPreventsFutureShiftedTimestamps(t *testing.T) {
	wib := time.FixedZone("WIB", 7*3600)
	nowUTC := time.Date(2026, 11, 30, 2, 45, 0, 0, time.UTC) // 09:45:00 WIB

	// 1. Nginx error.log uses local host time without timezone offset ("2026/11/30 09:44:50")
	errLine := `2026/11/30 09:44:50 [crit] 1024#1024: *39895 SSL_do_handshake() failed (SSL: error:14209102:SSL routines:tls_early_post_process_client_hello:unsupported protocol) while SSL handshaking, client: 143.198.187.233, server: 0.0.0.0:443`
	parsedErr := nginx.ParseErrorLogLineInLocation(errLine, nowUTC, wib)
	if parsedErr == nil {
		t.Fatal("expected nginx error log line to be parsed")
	}

	expectedUTC := time.Date(2026, 11, 30, 2, 44, 50, 0, time.UTC)
	if !parsedErr.Timestamp.Equal(expectedUTC) {
		t.Fatalf("expected UTC timestamp %s (09:44:50 WIB), got %s (WIB: %s)",
			expectedUTC.Format(time.RFC3339),
			parsedErr.Timestamp.Format(time.RFC3339),
			parsedErr.Timestamp.In(wib).Format(time.RFC3339),
		)
	}

	// Verify default ParseErrorLogLine uses host time.Local consistently
	defaultParsed := nginx.ParseErrorLogLine(errLine, nowUTC)
	expectedDefaultLocal, _ := time.ParseInLocation("2006/01/02 15:04:05", "2026/11/30 09:44:50", time.Local)
	if defaultParsed == nil || !defaultParsed.Timestamp.Equal(expectedDefaultLocal.UTC()) {
		t.Fatalf("expected ParseErrorLogLine to parse in time.Local (%s), got %+v", expectedDefaultLocal.UTC(), defaultParsed)
	}

	// 2. Firewalld syslog fallback ("Nov 30 09:44:50") also uses local host time without offset
	syslogLine := "Nov 30 09:44:50 srv kernel: FINAL_REJECT: IN=eth0 OUT= SRC=203.0.113.45 DST=198.51.100.10 PROTO=TCP SPT=54321 DPT=22"
	parsedFW := firewall.ParseFirewallLineInLocation(syslogLine, nowUTC, 5, wib)
	if parsedFW == nil {
		t.Fatal("expected syslog firewall line to be parsed")
	}
	if !parsedFW.Timestamp.Equal(expectedUTC) {
		t.Fatalf("expected firewall syslog UTC timestamp %s, got %s", expectedUTC.Format(time.RFC3339), parsedFW.Timestamp.Format(time.RFC3339))
	}
}

func TestPurgeMisparsedTelemetryEventsPreservesValidEvents(t *testing.T) {
	ctx := context.Background()
	repo := repository.NewMemoryRepository(nil)
	now := time.Date(2026, 11, 30, 2, 48, 0, 0, time.UTC) // 09:48:00 WIB

	seed := []models.TelemetryEvent{
		{
			ID:          "valid-http-1",
			Source:      models.SourceNginx,
			EventType:   "http_request",
			SourceIP:    "198.51.100.11",
			Severity:    models.SeverityInfo,
			Fingerprint: "fp-valid-http-1",
			OccurredAt:  now.Add(-2 * time.Minute),
			EventData:   map[string]interface{}{"endpoint": "/api/messages", "status_code": 200},
		},
		{
			ID:          "valid-fw-1",
			Source:      models.SourceFirewalld,
			EventType:   "connection_reject",
			SourceIP:    "203.0.113.55",
			Severity:    models.SeverityLow,
			Fingerprint: "fp-valid-fw-1",
			OccurredAt:  now.Add(-1 * time.Minute),
			EventData:   map[string]interface{}{"destination_port": 22},
		},
		{
			ID:          "misparsed-nginx-err-future",
			Source:      models.SourceNginx,
			EventType:   "nginx_error",
			SourceIP:    "143.198.187.233",
			Severity:    models.SeverityHigh,
			Fingerprint: "fp-bad-nginx-err-1",
			OccurredAt:  now.Add(7 * time.Hour), // 09:44 WIB wrongly stored as 09:44 UTC -> 16:44 WIB
			EventData:   map[string]interface{}{"level": "crit", "message": "SSL_do_handshake() failed"},
		},
		{
			ID:          "misparsed-fw-future",
			Source:      models.SourceFirewalld,
			EventType:   "packet_drop",
			SourceIP:    "203.0.113.99",
			Severity:    models.SeverityLow,
			Fingerprint: "fp-bad-fw-future",
			OccurredAt:  now.Add(6 * time.Hour),
			EventData:   map[string]interface{}{"destination_port": 445},
		},
	}

	if err := repo.SaveEventsBatch(ctx, seed); err != nil {
		t.Fatalf("SaveEventsBatch failed: %v", err)
	}

	purged, err := repo.PurgeMisparsedTelemetryEvents(ctx, now)
	if err != nil {
		t.Fatalf("PurgeMisparsedTelemetryEvents failed: %v", err)
	}
	if purged != 2 {
		t.Fatalf("expected 2 misparsed events purged, got %d", purged)
	}

	remaining, err := repo.ListEvents(ctx, models.EventFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListEvents failed: %v", err)
	}
	if remaining.Total != 2 {
		t.Fatalf("expected 2 valid events preserved, got %d", remaining.Total)
	}
	for _, ev := range remaining.Items {
		if ev.EventType == "nginx_error" || ev.OccurredAt.After(now) {
			t.Fatalf("unexpected misparsed event remained after purge: %+v", ev)
		}
	}
}

func TestValidateLocalhostDatabaseURLRejectsExternalPostgresHosts(t *testing.T) {
	validURLs := []string{
		"postgresql://telemetry_user:secret@127.0.0.1:5432/gettalk_security?sslmode=disable",
		"postgres://telemetry_user:secret@localhost:5432/gettalk_security",
		"postgresql://telemetry_user:secret@[::1]:5432/gettalk_security",
		"postgresql:///gettalk_security?host=/var/run/postgresql",
	}
	for _, u := range validURLs {
		if err := config.ValidateLocalhostDatabaseURL(u); err != nil {
			t.Fatalf("expected localhost database URL %q to be valid, got error: %v", u, err)
		}
	}

	externalURLs := []string{
		"postgres://avnadmin:secret@pg-3d4d51fe-sughara76-85f6.c.aivencloud.com:20324/defaultdb?sslmode=require",
		"postgresql://user:pass@192.168.1.20:5432/gettalk_security",
		"postgresql://user:pass@10.0.0.12:5432/gettalk_security",
		"postgresql://user:pass@db.supabase.co:5432/postgres",
	}
	for _, u := range externalURLs {
		if err := config.ValidateLocalhostDatabaseURL(u); err == nil {
			t.Fatalf("expected external database URL %q to be rejected, but it succeeded", u)
		}
	}
}




