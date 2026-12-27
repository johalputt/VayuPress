// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	dbpkg "github.com/johalputt/vayupress/internal/db"
	"github.com/johalputt/vayupress/internal/members"
	"github.com/johalputt/vayupress/internal/totp"
	"github.com/johalputt/vayupress/internal/users"
)

func memberTOTPTestApp(t *testing.T) (*App, *http.Cookie) {
	t.Helper()
	a := resetSessionApp(t)
	a.members = members.New(dbpkg.DB)
	m, err := a.members.Upsert(context.Background(), "boss@example.com")
	if err != nil {
		t.Fatal(err)
	}
	token, err := a.members.CreateSession(context.Background(), m.ID)
	if err != nil {
		t.Fatal(err)
	}
	return a, &http.Cookie{Name: memberCookie, Value: token}
}

func enableMailboxTOTPForTest(t *testing.T, a *App, email string) string {
	t.Helper()
	const secret = "JBSWY3DPEHPK3PXP"
	ctx := context.Background()
	if err := a.vayuMail.Accounts().SetTOTPSecret(ctx, email, secret); err != nil {
		t.Fatal(err)
	}
	if err := a.vayuMail.Accounts().EnableTOTP(ctx, email); err != nil {
		t.Fatal(err)
	}
	return secret
}

func memberTOTPReq(method, path, body string, cookie *http.Cookie) *http.Request {
	req := httptest.NewRequest(method, "http://localhost:8080"+path, strings.NewReader(body))
	req.Host = "localhost:8080"
	req.Header.Set("Origin", "http://localhost:8080")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.AddCookie(cookie)
	return req
}

func totpLastStep(t *testing.T, email string) int64 {
	t.Helper()
	var step int64
	if err := dbpkg.DB.QueryRowContext(context.Background(),
		`SELECT totp_last_step FROM vayumail_accounts WHERE email=?`, email).Scan(&step); err != nil {
		t.Fatal(err)
	}
	return step
}

func TestMemberTOTPBeginCannotReplaceEnabledFactor(t *testing.T) {
	a, cookie := memberTOTPTestApp(t)
	const email = "boss@example.com"
	enableMailboxTOTPForTest(t, a, email)
	before, enabled := a.vayuMail.Accounts().TOTPStatus(context.Background(), email)
	if !enabled {
		t.Fatal("fixture did not enable TOTP")
	}

	rec := httptest.NewRecorder()
	a.handleMemberTOTPBegin(rec, memberTOTPReq(http.MethodPost, "/api/v1/members/totp/begin", "", cookie))
	if rec.Code != http.StatusConflict {
		t.Fatalf("begin on an enabled factor returned %d, want %d; body=%s", rec.Code, http.StatusConflict, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "totp-enabled") {
		t.Errorf("refusal body does not name the state: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"secret"`) {
		t.Errorf("refused begin exposed a replacement secret: %s", rec.Body.String())
	}
	after, stillEnabled := a.vayuMail.Accounts().TOTPStatus(context.Background(), email)
	if !stillEnabled || after != before {
		t.Errorf("enabled factor changed: enabled=%v secret_changed=%v", stillEnabled, after != before)
	}
}

func TestMemberTOTPVerifyRefusesEnabledFactorWithoutConsumingCode(t *testing.T) {
	a, cookie := memberTOTPTestApp(t)
	const email = "boss@example.com"
	secret := enableMailboxTOTPForTest(t, a, email)
	code, err := totp.GenerateAt(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	beforeStep := totpLastStep(t, email)
	rec := httptest.NewRecorder()
	a.handleMemberTOTPVerify(rec, memberTOTPReq(http.MethodPost, "/api/v1/members/totp/verify",
		`{"code":"`+code+`"}`, cookie))
	if rec.Code != http.StatusConflict {
		t.Fatalf("verify on an enabled factor returned %d, want %d; body=%s", rec.Code, http.StatusConflict, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "totp-enabled") {
		t.Errorf("verify refusal body does not name the state: %s", rec.Body.String())
	}
	after, enabled := a.vayuMail.Accounts().TOTPStatus(context.Background(), email)
	if !enabled || after != secret {
		t.Errorf("verify changed an enabled factor: enabled=%v secret_changed=%v", enabled, after != secret)
	}
	if got := totpLastStep(t, email); got != beforeStep {
		t.Errorf("refused verify consumed the code (last step %d -> %d)", beforeStep, got)
	}
}

func TestMemberTOTPEnrolmentStillWorksWhenDisabled(t *testing.T) {
	a, cookie := memberTOTPTestApp(t)
	const email = "boss@example.com"
	accts := a.vayuMail.Accounts()
	if _, enabled := accts.TOTPStatus(context.Background(), email); enabled {
		t.Fatal("fixture started with TOTP enabled")
	}

	rec := httptest.NewRecorder()
	a.handleMemberTOTPBegin(rec, memberTOTPReq(http.MethodPost, "/api/v1/members/totp/begin", "", cookie))
	if rec.Code != http.StatusOK {
		t.Fatalf("begin on a disabled mailbox returned %d; body=%s", rec.Code, rec.Body.String())
	}
	var begun struct {
		Secret string `json:"secret"`
		URI    string `json:"uri"`
		QR     string `json:"qr"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &begun); err != nil {
		t.Fatal(err)
	}
	if begun.Secret == "" || begun.URI == "" || begun.QR == "" {
		t.Fatalf("begin did not return a complete enrolment: %+v", begun)
	}
	secret, enabled := accts.TOTPStatus(context.Background(), email)
	if enabled || secret == "" || secret != begun.Secret {
		t.Fatalf("after begin: enabled=%v stored_secret_matches=%v", enabled, secret == begun.Secret)
	}

	code, err := totp.GenerateAt(begun.Secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	a.handleMemberTOTPVerify(rec, memberTOTPReq(http.MethodPost, "/api/v1/members/totp/verify",
		`{"code":"`+code+`"}`, cookie))
	if rec.Code != http.StatusOK {
		t.Fatalf("verify of a pending enrolment returned %d; body=%s", rec.Code, rec.Body.String())
	}
	secret, enabled = accts.TOTPStatus(context.Background(), email)
	if !enabled || secret != begun.Secret {
		t.Errorf("after verify: enabled=%v stored_secret_matches=%v", enabled, secret == begun.Secret)
	}
}

func TestMemberTOTPWorksForHandedOverMailbox(t *testing.T) {
	a, cookie := memberTOTPTestApp(t)
	const email = "boss@example.com"
	accts := a.vayuMail.Accounts()
	if err := accts.HandOver(context.Background(), email, "operator", ""); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	a.handleMemberTOTPBegin(rec, memberTOTPReq(http.MethodPost, "/api/v1/members/totp/begin", "", cookie))
	if rec.Code != http.StatusOK {
		t.Fatalf("holder begin on a handed-over mailbox returned %d; body=%s", rec.Code, rec.Body.String())
	}
	var begun struct {
		Secret string `json:"secret"`
		URI    string `json:"uri"`
		QR     string `json:"qr"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &begun); err != nil {
		t.Fatal(err)
	}
	if begun.Secret == "" || begun.URI == "" || begun.QR == "" {
		t.Fatalf("holder begin on a handed-over mailbox returned an incomplete enrolment: %+v", begun)
	}

	code, err := totp.GenerateAt(begun.Secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	a.handleMemberTOTPVerify(rec, memberTOTPReq(http.MethodPost, "/api/v1/members/totp/verify",
		`{"code":"`+code+`"}`, cookie))
	if rec.Code != http.StatusOK {
		t.Fatalf("holder verify on a handed-over mailbox returned %d; body=%s", rec.Code, rec.Body.String())
	}
	if _, enabled := accts.TOTPStatus(context.Background(), email); !enabled {
		t.Fatal("holder verify did not enable TOTP on a handed-over mailbox")
	}

	code, err = totp.GenerateAt(begun.Secret, time.Now().Add(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	a.handleMemberTOTPDisable(rec, memberTOTPReq(http.MethodPost, "/api/v1/members/totp/disable",
		`{"code":"`+code+`"}`, cookie))
	if rec.Code != http.StatusOK {
		t.Fatalf("holder disable on a handed-over mailbox returned %d; body=%s", rec.Code, rec.Body.String())
	}
	if _, enabled := accts.TOTPStatus(context.Background(), email); enabled {
		t.Error("holder disable did not turn TOTP off on a handed-over mailbox")
	}
}

func TestMemberTOTPDisableStillRequiresAndAcceptsCurrentCode(t *testing.T) {
	a, cookie := memberTOTPTestApp(t)
	const email = "boss@example.com"
	secret := enableMailboxTOTPForTest(t, a, email)
	accts := a.vayuMail.Accounts()

	rec := httptest.NewRecorder()
	a.handleMemberTOTPDisable(rec, memberTOTPReq(http.MethodPost, "/api/v1/members/totp/disable",
		`{"code":"000000"}`, cookie))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("disable with a wrong code returned %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if _, enabled := accts.TOTPStatus(context.Background(), email); !enabled {
		t.Fatal("a wrong code turned 2FA off")
	}

	code, err := totp.GenerateAt(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	a.handleMemberTOTPDisable(rec, memberTOTPReq(http.MethodPost, "/api/v1/members/totp/disable",
		`{"code":"`+code+`"}`, cookie))
	if rec.Code != http.StatusOK {
		t.Fatalf("disable with the current code returned %d; body=%s", rec.Code, rec.Body.String())
	}
	if _, enabled := accts.TOTPStatus(context.Background(), email); enabled {
		t.Error("disable did not turn 2FA off")
	}
}

func TestOperatorTOTPRefusesReplacementAndStillAllowsDisable(t *testing.T) {
	a := resetSessionApp(t)
	const email = "boss@example.com"
	enableMailboxTOTPForTest(t, a, email)
	before, _ := a.vayuMail.Accounts().TOTPStatus(context.Background(), email)
	admin := &users.User{ID: "admin-test", Email: "admin@example.com", Role: users.RoleAdmin}

	rec := postJSONAs(a.handleVayuOSAccountTOTP, `{"email":"`+email+`","action":"begin"}`, admin)
	if rec.Code != http.StatusConflict {
		t.Fatalf("operator begin on an enabled mailbox returned %d, want %d; body=%s", rec.Code, http.StatusConflict, rec.Body.String())
	}
	if after, enabled := a.vayuMail.Accounts().TOTPStatus(context.Background(), email); !enabled || after != before {
		t.Errorf("operator begin changed an enabled factor: enabled=%v secret_changed=%v", enabled, after != before)
	}

	code, err := totp.GenerateAt(before, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	beforeStep := totpLastStep(t, email)
	rec = postJSONAs(a.handleVayuOSAccountTOTP,
		`{"email":"`+email+`","action":"verify","code":"`+code+`"}`, admin)
	if rec.Code != http.StatusConflict {
		t.Fatalf("operator verify on an enabled factor returned %d, want %d; body=%s", rec.Code, http.StatusConflict, rec.Body.String())
	}
	if got := totpLastStep(t, email); got != beforeStep {
		t.Errorf("operator verify on an enabled factor consumed a code (last step %d -> %d)", beforeStep, got)
	}

	rec = postJSONAs(a.handleVayuOSAccountTOTP, `{"email":"`+email+`","action":"disable"}`, admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("operator disable returned %d; body=%s", rec.Code, rec.Body.String())
	}
	if _, enabled := a.vayuMail.Accounts().TOTPStatus(context.Background(), email); enabled {
		t.Error("operator disable did not turn the factor off")
	}
}

func TestOperatorTOTPRefusesHandedOverMailbox(t *testing.T) {
	a := resetSessionApp(t)
	const email = "boss@example.com"
	if err := a.vayuMail.Accounts().HandOver(context.Background(), email, "operator", ""); err != nil {
		t.Fatal(err)
	}
	admin := &users.User{ID: "admin-test", Email: "admin@example.com", Role: users.RoleAdmin}
	rec := postJSONAs(a.handleVayuOSAccountTOTP, `{"email":"`+email+`","action":"begin"}`, admin)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("operator begin on a handed-over mailbox returned %d, want %d; body=%s", rec.Code, http.StatusForbidden, rec.Body.String())
	}
}
