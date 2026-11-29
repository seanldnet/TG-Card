package database

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/seanldnet/TG-Card/internal/config"
	"github.com/seanldnet/TG-Card/internal/tron"
)

func setupWalletRechargeTest(t *testing.T) (*sql.DB, WalletRecharge) {
	t.Helper()
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver: "sqlite", DatabaseDSN: ":memory:"})
	if err != nil { t.Fatal(err) }
	if err := Migrate(ctx, db, "sqlite"); err != nil { db.Close(); t.Fatal(err) }
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx, "INSERT INTO telegram_users(id,telegram_user_id,created_at,updated_at) VALUES(?,?,?,?)", "user-row", "user-1", now, now); err != nil { db.Close(); t.Fatal(err) }
	recharge, err := CreateWalletRecharge(ctx, db, "sqlite", "bot-1", "user-1", "chat-1", 1_000_000, time.Hour)
	if err != nil { db.Close(); t.Fatal(err) }
	return db, recharge
}

func recordRechargeTransfer(t *testing.T, db *sql.DB, recharge WalletRecharge, transactionID string, amount int64) {
	t.Helper()
	ctx := context.Background()
	transfer := tron.Transfer{
		TransactionID: transactionID,
		From: "TFromAddress", To: "TReceiveAddress",
		AmountAtomic: amount, Decimals: 6, BlockTimestamp: time.Now().UTC().UnixMilli(),
	}
	if _, err := RecordTRC20Transfer(ctx, db, "sqlite", transfer); err != nil { t.Fatal(err) }
	// Confirmation atomically binds this unmatched transfer to the recharge.
}

func TestConfirmWalletRechargeRequiresTransferBoundToRecharge(t *testing.T) {
	ctx := context.Background()
	db, recharge := setupWalletRechargeTest(t)
	defer db.Close()
	transactionID := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	if _, _, err := ConfirmWalletRecharge(ctx, db, "sqlite", recharge.ID, transactionID); err == nil {
		t.Fatal("unrecorded chain transaction must not credit a wallet")
	}
	if balance, err := GetTelegramWalletBalance(ctx, db, "sqlite", "user-1"); err != nil || balance != 0 {
		t.Fatalf("wallet balance after rejected confirmation = %d, err=%v; want 0", balance, err)
	}
}

func TestConfirmWalletRechargeRejectsMismatchedOrReusedTransfer(t *testing.T) {
	ctx := context.Background()
	db, recharge := setupWalletRechargeTest(t)
	defer db.Close()
	transactionID := "1123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	recordRechargeTransfer(t, db, recharge, transactionID, recharge.PaymentAmountAtomic+1)

	if _, _, err := ConfirmWalletRecharge(ctx, db, "sqlite", recharge.ID, transactionID); err == nil {
		t.Fatal("chain transfer with a different invoice amount must not credit a wallet")
	}
	if balance, err := GetTelegramWalletBalance(ctx, db, "sqlite", "user-1"); err != nil || balance != 0 {
		t.Fatalf("wallet balance after amount mismatch = %d, err=%v; want 0", balance, err)
	}
}

func TestConfirmWalletRechargeIsIdempotentAndBindsTransfer(t *testing.T) {
	ctx := context.Background()
	db, recharge := setupWalletRechargeTest(t)
	defer db.Close()
	transactionID := "2123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	recordRechargeTransfer(t, db, recharge, transactionID, recharge.PaymentAmountAtomic)

	paid, balance, err := ConfirmWalletRecharge(ctx, db, "sqlite", recharge.ID, transactionID)
	if err != nil { t.Fatal(err) }
	if paid.Status != "paid" || balance != recharge.AmountAtomic {
		t.Fatalf("first confirmation: status=%q balance=%d; want paid and %d", paid.Status, balance, recharge.AmountAtomic)
	}
	var transferStatus, linkedRechargeID string
	if err := db.QueryRowContext(ctx, "SELECT status,COALESCE(wallet_recharge_id,'') FROM payment_transactions WHERE transaction_id=?", transactionID).Scan(&transferStatus,&linkedRechargeID); err != nil {
		t.Fatal(err)
	}
	if transferStatus != "matched" || linkedRechargeID != recharge.ID {
		t.Fatalf("transfer binding: status=%q recharge=%q; want matched and %q", transferStatus, linkedRechargeID, recharge.ID)
	}
	_, balance, err = ConfirmWalletRecharge(ctx, db, "sqlite", recharge.ID, transactionID)
	if err != nil { t.Fatal(err) }
	if balance != recharge.AmountAtomic {
		t.Fatalf("idempotent retry changed balance to %d; want %d", balance, recharge.AmountAtomic)
	}
}

func TestConfirmWalletRechargeRejectsTransferAlreadyAssignedElsewhere(t *testing.T) {
	ctx := context.Background()
	db, recharge := setupWalletRechargeTest(t)
	defer db.Close()
	transactionID := "3123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	recordRechargeTransfer(t, db, recharge, transactionID, recharge.PaymentAmountAtomic)
	if _, err := db.ExecContext(ctx, "UPDATE payment_transactions SET status='matched',order_id='existing-order',wallet_recharge_id=NULL WHERE transaction_id=?", transactionID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ConfirmWalletRecharge(ctx, db, "sqlite", recharge.ID, transactionID); err == nil {
		t.Fatal("a transfer already assigned to an order must not credit a wallet")
	}
	if balance, err := GetTelegramWalletBalance(ctx, db, "sqlite", "user-1"); err != nil || balance != 0 {
		t.Fatalf("wallet balance after reused transfer = %d, err=%v; want 0", balance, err)
	}
}


func TestFindExpiredWalletRechargeMatchesTransferBeforeExpiryWhenScannedLate(t *testing.T) {
	ctx := context.Background()
	db, recharge := setupWalletRechargeTest(t)
	defer db.Close()

	now := time.Now().UTC()
	createdAt := now.Add(-2 * time.Hour)
	expiresAt := now.Add(-time.Hour)
	if _, err := db.ExecContext(ctx, "UPDATE wallet_recharges SET status='expired',created_at=?,expires_at=? WHERE id=?",
		createdAt.Format(time.RFC3339Nano), expiresAt.Format(time.RFC3339Nano), recharge.ID); err != nil {
		t.Fatal(err)
	}

	// The transfer was confirmed on chain before invoice expiry, but the
	// expiry worker marked the recharge expired before the next scan.
	blockTime := createdAt.Add(30 * time.Minute)
	matched, err := FindExpiredWalletRechargeByAmount(ctx, db, "sqlite", recharge.PaymentAmountAtomic, blockTime.UnixMilli())
	if err != nil {
		t.Fatalf("find late-scanned on-time transfer: %v", err)
	}
	if matched.ID != recharge.ID {
		t.Fatalf("matched recharge %q; want %q", matched.ID, recharge.ID)
	}

	// A transfer that predates the recharge must not be associated with it.
	_, err = FindExpiredWalletRechargeByAmount(ctx, db, "sqlite", recharge.PaymentAmountAtomic, createdAt.Add(-time.Minute).UnixMilli())
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("pre-creation transfer lookup error = %v; want sql.ErrNoRows", err)
	}
}


func TestFlagExpiredPendingWalletRechargeTransferHandlesExpiryWorkerRace(t *testing.T) {
	ctx := context.Background()
	db, recharge := setupWalletRechargeTest(t)
	defer db.Close()
	transactionID := "4123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	recordRechargeTransfer(t, db, recharge, transactionID, recharge.PaymentAmountAtomic)

	now := time.Now().UTC()
	createdAt := now.Add(-2 * time.Hour)
	expiresAt := now.Add(-time.Hour)
	if _, err := db.ExecContext(ctx, "UPDATE wallet_recharges SET created_at=?, expires_at=? WHERE id=?",
		createdAt.Format(time.RFC3339Nano), expiresAt.Format(time.RFC3339Nano), recharge.ID); err != nil {
		t.Fatal(err)
	}
	// The transfer itself landed within the invoice window; only the scanner is late.
	if _, err := db.ExecContext(ctx, "UPDATE payment_transactions SET block_timestamp_ms=? WHERE transaction_id=?",
		createdAt.Add(30*time.Minute).UnixMilli(), transactionID); err != nil {
		t.Fatal(err)
	}

	note := "expired invoice requires manual credit review"
	if err := FlagExpiredPendingWalletRechargeTransfer(ctx, db, "sqlite", recharge.ID, transactionID, note); err != nil {
		t.Fatalf("flag expired pending recharge transfer: %v", err)
	}
	var rechargeStatus, transferStatus, linkedRechargeID, reconciliationNote string
	if err := db.QueryRowContext(ctx, "SELECT status FROM wallet_recharges WHERE id=?", recharge.ID).Scan(&rechargeStatus); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, "SELECT status, COALESCE(wallet_recharge_id,''), reconciliation_note FROM payment_transactions WHERE transaction_id=?", transactionID).Scan(&transferStatus, &linkedRechargeID, &reconciliationNote); err != nil {
		t.Fatal(err)
	}
	if rechargeStatus != "expired" || transferStatus != "reconciliation_required" || linkedRechargeID != recharge.ID || reconciliationNote != note {
		t.Fatalf("recharge=%q transfer=%q linked=%q note=%q; want expired, reconciliation_required, linked recharge and note", rechargeStatus, transferStatus, linkedRechargeID, reconciliationNote)
	}
	if balance, err := GetTelegramWalletBalance(ctx, db, "sqlite", "user-1"); err != nil || balance != 0 {
		t.Fatalf("manual-review transfer credited wallet: balance=%d err=%v", balance, err)
	}
}
