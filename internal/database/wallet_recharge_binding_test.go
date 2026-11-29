package database

import (
	"context"
	"database/sql"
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

func recordAndClassifyRechargeTransfer(t *testing.T, db *sql.DB, recharge WalletRecharge, transactionID string, amount int64) {
	t.Helper()
	ctx := context.Background()
	transfer := tron.Transfer{
		TransactionID: transactionID,
		From: "TFromAddress", To: "TReceiveAddress",
		AmountAtomic: amount, Decimals: 6, BlockTimestamp: time.Now().UTC().UnixMilli(),
	}
	if _, err := RecordTRC20Transfer(ctx, db, "sqlite", transfer); err != nil { t.Fatal(err) }
	if err := ClassifyTRC20RechargeTransfer(ctx, db, "sqlite", transactionID, recharge.ID, "verified incoming recharge"); err != nil { t.Fatal(err) }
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
	recordAndClassifyRechargeTransfer(t, db, recharge, transactionID, recharge.PaymentAmountAtomic+1)

	if _, _, err := ConfirmWalletRecharge(ctx, db, "sqlite", recharge.ID, transactionID); err == nil {
		t.Fatal("chain transfer with a different invoice amount must not credit a wallet")
	}
	if balance, err := GetTelegramWalletBalance(ctx, db, "sqlite", "user-1"); err != nil || balance != 0 {
		t.Fatalf("wallet balance after amount mismatch = %d, err=%v; want 0", balance, err)
	}
}

func TestConfirmWalletRechargeIsIdempotentForBoundTransfer(t *testing.T) {
	ctx := context.Background()
	db, recharge := setupWalletRechargeTest(t)
	defer db.Close()
	transactionID := "2123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	recordAndClassifyRechargeTransfer(t, db, recharge, transactionID, recharge.PaymentAmountAtomic)

	paid, balance, err := ConfirmWalletRecharge(ctx, db, "sqlite", recharge.ID, transactionID)
	if err != nil { t.Fatal(err) }
	if paid.Status != "paid" || balance != recharge.AmountAtomic {
		t.Fatalf("first confirmation: status=%q balance=%d; want paid and %d", paid.Status, balance, recharge.AmountAtomic)
	}
	_, balance, err = ConfirmWalletRecharge(ctx, db, "sqlite", recharge.ID, transactionID)
	if err != nil { t.Fatal(err) }
	if balance != recharge.AmountAtomic {
		t.Fatalf("idempotent retry changed balance to %d; want %d", balance, recharge.AmountAtomic)
	}
}
