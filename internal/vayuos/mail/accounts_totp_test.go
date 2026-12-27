// SPDX-License-Identifier: Apache-2.0

package mail

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func totpAccountStore(t *testing.T) (*AccountStore, context.Context) {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	s, err := NewAccountStore(db)
	if err != nil {
		t.Fatal(err)
	}
	s.SetDefaultDomain("example.com")
	if err := s.Create(context.Background(), "dana@example.com", "hash", "Dana", "mailbox"); err != nil {
		t.Fatal(err)
	}
	return s, context.Background()
}

func TestSetTOTPSecretRefusesAnEnabledFactor(t *testing.T) {
	s, ctx := totpAccountStore(t)
	const email = "dana@example.com"
	if err := s.SetTOTPSecret(ctx, email, "JBSWY3DPEHPK3PXP"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnableTOTP(ctx, email); err != nil {
		t.Fatal(err)
	}
	before, enabled := s.TOTPStatus(ctx, email)
	if !enabled || before == "" {
		t.Fatal("fixture did not enable TOTP")
	}

	err := s.SetTOTPSecret(ctx, email, "KRSXG5CTMVRXEZLU")
	if !errors.Is(err, ErrTOTPEnabled) {
		t.Fatalf("SetTOTPSecret on an enabled factor returned %v, want ErrTOTPEnabled", err)
	}
	after, stillEnabled := s.TOTPStatus(ctx, email)
	if !stillEnabled || after != before {
		t.Errorf("a refused begin changed the factor: enabled=%v secret_changed=%v", stillEnabled, after != before)
	}

	// A second EnableTOTP must not turn a refused replacement into an active
	// factor, and must not silently succeed on an already-enabled account.
	if err := s.EnableTOTP(ctx, email); !errors.Is(err, ErrTOTPEnabled) {
		t.Fatalf("EnableTOTP on an enabled factor returned %v, want ErrTOTPEnabled", err)
	}
}

func TestConcurrentTOTPBeginNeverTouchesEnabledFactor(t *testing.T) {
	s, ctx := totpAccountStore(t)
	const email = "dana@example.com"
	if err := s.SetTOTPSecret(ctx, email, "JBSWY3DPEHPK3PXP"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnableTOTP(ctx, email); err != nil {
		t.Fatal(err)
	}
	before, _ := s.TOTPStatus(ctx, email)

	const workers = 8
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- s.SetTOTPSecret(ctx, email, fmt.Sprintf("REPLACEMENTSECRET%d", i))
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, ErrTOTPEnabled) {
			t.Errorf("concurrent begin returned %v, want ErrTOTPEnabled", err)
		}
	}
	after, enabled := s.TOTPStatus(ctx, email)
	if !enabled || after != before {
		t.Errorf("a concurrent begin changed an enabled factor: enabled=%v secret_changed=%v", enabled, after != before)
	}
}

func TestSetTOTPSecretRefusesHandedOverMailbox(t *testing.T) {
	s := handoverDB(t)
	var err error
	s, err = NewAccountStore(s.db)
	if err != nil {
		t.Fatal(err)
	}
	s.SetDefaultDomain("studio.test")
	ctx := context.Background()
	const (
		enabledBox = "bob@studio.test"
		pendingBox = "carol@studio.test"
	)
	for _, email := range []string{enabledBox, pendingBox} {
		if err := s.Create(ctx, email, "hash", email, "mailbox"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetTOTPSecret(ctx, enabledBox, "JBSWY3DPEHPK3PXP"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnableTOTP(ctx, enabledBox); err != nil {
		t.Fatal(err)
	}
	before, _ := s.TOTPStatus(ctx, enabledBox)
	if err := s.HandOver(ctx, enabledBox, "operator", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.HandOver(ctx, pendingBox, "operator", ""); err != nil {
		t.Fatal(err)
	}

	if err := s.SetTOTPSecret(ctx, enabledBox, "KRSXG5CTMVRXEZLU"); !errors.Is(err, ErrHandedOverAccount) {
		t.Errorf("SetTOTPSecret on a handed-over enabled mailbox returned %v, want ErrHandedOverAccount", err)
	}
	if after, enabled := s.TOTPStatus(ctx, enabledBox); !enabled || after != before {
		t.Errorf("handed-over mailbox's enabled factor changed: enabled=%v secret_changed=%v", enabled, after != before)
	}
	if err := s.SetTOTPSecret(ctx, pendingBox, "JBSWY3DPEHPK3PXP"); !errors.Is(err, ErrHandedOverAccount) {
		t.Errorf("SetTOTPSecret on a handed-over mailbox returned %v, want ErrHandedOverAccount", err)
	}
	if err := s.EnableTOTP(ctx, pendingBox); !errors.Is(err, ErrHandedOverAccount) {
		t.Errorf("EnableTOTP on a handed-over mailbox returned %v, want ErrHandedOverAccount", err)
	}
	if _, enabled := s.TOTPStatus(ctx, pendingBox); enabled {
		t.Error("a handed-over mailbox gained an enabled factor")
	}
}

func TestHandedOverMailboxHolderManagesTOTP(t *testing.T) {
	s := handoverDB(t)
	var err error
	s, err = NewAccountStore(s.db)
	if err != nil {
		t.Fatal(err)
	}
	s.SetDefaultDomain("studio.test")
	ctx := context.Background()
	const email = "holder@studio.test"
	if err := s.Create(ctx, email, "hash", "Holder", "mailbox"); err != nil {
		t.Fatal(err)
	}
	if err := s.HandOver(ctx, email, "operator", ""); err != nil {
		t.Fatal(err)
	}

	// The operator path still refuses a handed-over mailbox.
	if err := s.SetTOTPSecret(ctx, email, "JBSWY3DPEHPK3PXP"); !errors.Is(err, ErrHandedOverAccount) {
		t.Errorf("operator SetTOTPSecret on a handed-over mailbox returned %v, want ErrHandedOverAccount", err)
	}
	if err := s.EnableTOTP(ctx, email); !errors.Is(err, ErrHandedOverAccount) {
		t.Errorf("operator EnableTOTP on a handed-over mailbox returned %v, want ErrHandedOverAccount", err)
	}
	if err := s.DisableTOTP(ctx, email); !errors.Is(err, ErrHandedOverAccount) {
		t.Errorf("operator DisableTOTP on a handed-over mailbox returned %v, want ErrHandedOverAccount", err)
	}

	// The holder can still begin, enable and disable their own factor.
	if err := s.SetTOTPSecretAsHolder(ctx, email, "JBSWY3DPEHPK3PXP"); err != nil {
		t.Fatalf("holder begin on a handed-over mailbox: %v", err)
	}
	if secret, enabled := s.TOTPStatus(ctx, email); secret == "" || enabled {
		t.Fatalf("after holder begin: secret=%v enabled=%v, want pending", secret != "", enabled)
	}
	if err := s.EnableTOTPAsHolder(ctx, email); err != nil {
		t.Fatalf("holder verify on a handed-over mailbox: %v", err)
	}
	if _, enabled := s.TOTPStatus(ctx, email); !enabled {
		t.Fatal("holder verify did not enable TOTP on a handed-over mailbox")
	}
	if err := s.DisableTOTPAsHolder(ctx, email); err != nil {
		t.Fatalf("holder disable on a handed-over mailbox: %v", err)
	}
	if _, enabled := s.TOTPStatus(ctx, email); enabled {
		t.Fatal("holder disable did not turn TOTP off on a handed-over mailbox")
	}
}

func TestTOTPEnrolmentStillWorksWhenDisabled(t *testing.T) {
	s, ctx := totpAccountStore(t)
	const email = "dana@example.com"
	if err := s.SetTOTPSecret(ctx, email, "JBSWY3DPEHPK3PXP"); err != nil {
		t.Fatal(err)
	}
	secret, enabled := s.TOTPStatus(ctx, email)
	if secret == "" || enabled {
		t.Fatalf("after begin: secret=%v enabled=%v, want a pending secret", secret != "", enabled)
	}
	if err := s.EnableTOTP(ctx, email); err != nil {
		t.Fatal(err)
	}
	secret, enabled = s.TOTPStatus(ctx, email)
	if secret == "" || !enabled {
		t.Fatalf("after verify: secret=%v enabled=%v, want an enabled factor", secret != "", enabled)
	}
}
