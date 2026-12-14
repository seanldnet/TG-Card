package database

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/seanldnet/TG-Card/internal/config"
	"github.com/seanldnet/TG-Card/internal/tron"
)

func TestPaymentTransactionLedgerIsIdempotentAndClassifiable(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver: "sqlite", DatabaseDSN: ":memory:"})
	if err != nil { t.Fatal(err) }
	defer db.Close()
	if err := Migrate(ctx, db, "sqlite"); err != nil { t.Fatal(err) }

	transfer := tron.Transfer{
		TransactionID: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		From: "TFromAddress", To: "TReceiveAddress", AmountAtomic: 1234567,
		Decimals: 6, BlockTimestamp: 1794700000000,
	}
	inserted, err := RecordTRC20Transfer(ctx, db, "sqlite", transfer)
	if err != nil { t.Fatal(err) }
	if !inserted { t.Fatal("first transfer insert should be new") }
	inserted, err = RecordTRC20Transfer(ctx, db, "sqlite", transfer)
	if err != nil { t.Fatal(err) }
	if inserted { t.Fatal("duplicate transfer should be idempotently ignored") }

	if err := ClassifyTRC20Transfer(ctx, db, "sqlite", transfer.TransactionID, "reconciliation_required", "order-1", "payment arrived after order expiry"); err != nil {
		t.Fatal(err)
	}
	items, err := ListPaymentTransactions(ctx, db, 10)
	if err != nil { t.Fatal(err) }
	if len(items) != 1 { t.Fatalf("got %d ledger rows, want 1", len(items)) }
	got := items[0]
	if got.Status != "reconciliation_required" || got.OrderID != "order-1" || got.AmountAtomic != transfer.AmountAtomic {
		t.Fatalf("unexpected ledger transaction: %+v", got)
	}
	status, err := GetTRC20TransferStatus(ctx, db, "sqlite", transfer.TransactionID)
	if err != nil { t.Fatal(err) }
	if status != "reconciliation_required" { t.Fatalf("got status %q, want reconciliation_required", status) }
}


func TestManualTRC20ReconciliationMatchesExactPaymentAndReservesLateStock(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver:"sqlite", DatabaseDSN:":memory:"})
	if err != nil { t.Fatal(err) }
	defer db.Close()
	if err := Migrate(ctx,db,"sqlite"); err != nil { t.Fatal(err) }
	product, err := CreateProduct(ctx,db,"sqlite",Product{Name:"Reconciliation card",PriceMinor:1500,Currency:"USDT",DeliveryType:"card",Status:1}); if err != nil { t.Fatal(err) }
	if _, err := ImportProductKeys(ctx,db,"sqlite",product.ID,[]StockSecret{{Ciphertext:"late-card-cipher",Fingerprint:"late-card-fp"}}); err != nil { t.Fatal(err) }
	order, err := CreateOrder(ctx,db,"sqlite","bot-reconcile","user-reconcile","chat-reconcile",product.ID,time.Minute); if err != nil { t.Fatal(err) }
	if _, err := db.ExecContext(ctx,"UPDATE orders SET expires_at=? WHERE id=?",time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano),order.ID); err != nil { t.Fatal(err) }
	if _, err := ExpirePendingOrders(ctx,db,"sqlite",10); err != nil { t.Fatal(err) }
	transfer := tron.Transfer{TransactionID:"abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",From:"TFrom",To:"TReceive",AmountAtomic:order.PaymentAmountAtomic,Decimals:6,BlockTimestamp:time.Now().UTC().Add(time.Second).UnixMilli()}
	if _, err := RecordTRC20Transfer(ctx,db,"sqlite",transfer); err != nil { t.Fatal(err) }
	if err := ReconcileTRC20Transfer(ctx,db,"sqlite",transfer.TransactionID,"TReceive",order.ID,""); err == nil {
		t.Fatal("late payment reconciliation must require an operator audit note")
	}
	if status, err := GetTRC20TransferStatus(ctx, db, "sqlite", transfer.TransactionID); err != nil || status != "unmatched" {
		t.Fatalf("rejected reconciliation must leave transfer unmatched, status=%q err=%v", status, err)
	}
	if err := ReconcileTRC20Transfer(ctx,db,"sqlite",transfer.TransactionID,"TReceive",order.ID,"late payment verified against chain transaction"); err != nil { t.Fatal(err) }
	items, err := ListOrders(ctx,db); if err != nil { t.Fatal(err) }; if len(items)!=1 || items[0].Status!="paid" || items[0].StockReserved { t.Fatalf("late order state: %+v",items) }
	status, err := GetTRC20TransferStatus(ctx,db,"sqlite",transfer.TransactionID); if err != nil { t.Fatal(err) }; if status!="matched" { t.Fatalf("status=%q",status) }
	delivery, err := GetOrderDelivery(ctx,db,"sqlite",order.ID); if err != nil { t.Fatal(err) }; if delivery.SecretCiphertext!="late-card-cipher" { t.Fatalf("delivery=%+v",delivery) }
	if err := ReconcileTRC20Transfer(ctx,db,"sqlite",transfer.TransactionID,"TReceive",order.ID,"repeat"); err != nil { t.Fatalf("idempotent retry: %v",err) }
}


func TestFindExpiredTRC20OrderByAmountFlagsLateInvoice(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver:"sqlite", DatabaseDSN:":memory:"})
	if err != nil { t.Fatal(err) }
	defer db.Close()
	if err := Migrate(ctx, db, "sqlite"); err != nil { t.Fatal(err) }
	product, err := CreateProduct(ctx, db, "sqlite", Product{Name:"Late payment card",PriceMinor:1200,Currency:"USDT",DeliveryType:"card",Status:1})
	if err != nil { t.Fatal(err) }
	if _, err := ImportProductKeys(ctx, db, "sqlite", product.ID, []StockSecret{{Ciphertext:"late-key",Fingerprint:"late-key"}}); err != nil { t.Fatal(err) }
	order, err := CreateOrder(ctx, db, "sqlite", "bot-late", "user-late", "chat-late", product.ID, time.Minute)
	if err != nil { t.Fatal(err) }
	expiredAt := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx, "UPDATE orders SET expires_at=? WHERE id=?", expiredAt, order.ID); err != nil { t.Fatal(err) }
	if _, err := ExpirePendingOrders(ctx, db, "sqlite", 10); err != nil { t.Fatal(err) }
	blockTime := time.Now().UTC().Add(time.Second).UnixMilli()
	if _, err := MatchPendingTRC20Order(ctx, db, "sqlite", order.PaymentAmountAtomic, blockTime); err != sql.ErrNoRows {
		t.Fatalf("active matcher error=%v, want no rows", err)
	}
	lateOrder, err := FindExpiredTRC20OrderByAmount(ctx, db, "sqlite", order.PaymentAmountAtomic, blockTime)
	if err != nil { t.Fatal(err) }
	if lateOrder.ID != order.ID || lateOrder.Status != "expired" {
		t.Fatalf("late order mismatch: %+v", lateOrder)
	}
}

func TestFindTRC20AmountMismatchOrderFlagsUnderpaymentAndOverpayment(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver:"sqlite", DatabaseDSN:":memory:"})
	if err != nil { t.Fatal(err) }
	defer db.Close()
	if err := Migrate(ctx, db, "sqlite"); err != nil { t.Fatal(err) }
	product, err := CreateProduct(ctx, db, "sqlite", Product{Name:"Amount mismatch card",PriceMinor:1500,Currency:"USDT",DeliveryType:"card",Status:1})
	if err != nil { t.Fatal(err) }
	if _, err := ImportProductKeys(ctx, db, "sqlite", product.ID, []StockSecret{{Ciphertext:"mismatch-key",Fingerprint:"mismatch-key"}}); err != nil { t.Fatal(err) }
	order, err := CreateOrder(ctx, db, "sqlite", "bot-mismatch", "user-mismatch", "chat-mismatch", product.ID, time.Hour)
	if err != nil { t.Fatal(err) }
	blockTime := time.Now().UTC().Add(time.Second).UnixMilli()
	for _, tc := range []struct{name string; amount int64; want string}{
		{name:"underpayment", amount:order.PaymentAmountAtomic-1, want:"underpayment"},
		{name:"overpayment", amount:order.PaymentAmountAtomic+1, want:"overpayment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found, kind, err := FindTRC20AmountMismatchOrder(ctx, db, "sqlite", tc.amount, blockTime)
			if err != nil { t.Fatal(err) }
			if found.ID != order.ID || kind != tc.want { t.Fatalf("found order=%s kind=%s, want order=%s kind=%s", found.ID, kind, order.ID, tc.want) }
		})
	}
	if _, _, err := FindTRC20AmountMismatchOrder(ctx, db, "sqlite", order.PaymentAmountAtomic, blockTime); err != sql.ErrNoRows {
		t.Fatalf("exact amount should not be treated as mismatch, got %v", err)
	}
}

func TestManualTRC20ReconciliationRejectsWrongAddressAmountAndReuse(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver:"sqlite", DatabaseDSN:":memory:"})
	if err != nil { t.Fatal(err) }
	defer db.Close()
	if err := Migrate(ctx, db, "sqlite"); err != nil { t.Fatal(err) }
	product, err := CreateProduct(ctx, db, "sqlite", Product{Name:"Validation card",PriceMinor:1000,Currency:"USDT",DeliveryType:"card",Status:1})
	if err != nil { t.Fatal(err) }
	if _, err := ImportProductKeys(ctx, db, "sqlite", product.ID, []StockSecret{{Ciphertext:"key-one",Fingerprint:"key-one"},{Ciphertext:"key-two",Fingerprint:"key-two"}}); err != nil { t.Fatal(err) }
	first, err := CreateOrder(ctx, db, "sqlite", "bot-validation", "user-one", "chat-one", product.ID, time.Hour)
	if err != nil { t.Fatal(err) }
	second, err := CreateOrder(ctx, db, "sqlite", "bot-validation", "user-two", "chat-two", product.ID, time.Hour)
	if err != nil { t.Fatal(err) }
	blockTime := time.Now().UTC().Add(time.Second).UnixMilli()
	valid := tron.Transfer{TransactionID:"abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",From:"TFrom",To:"TReceive",AmountAtomic:first.PaymentAmountAtomic,Decimals:6,BlockTimestamp:blockTime}
	if _, err := RecordTRC20Transfer(ctx, db, "sqlite", valid); err != nil { t.Fatal(err) }
	if err := ReconcileTRC20Transfer(ctx, db, "sqlite", valid.TransactionID, "TWrong", first.ID, ""); err == nil { t.Fatal("wrong receiving address must be rejected") }
	wrongAmount := valid
	wrongAmount.TransactionID = "1123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	wrongAmount.AmountAtomic++
	if _, err := RecordTRC20Transfer(ctx, db, "sqlite", wrongAmount); err != nil { t.Fatal(err) }
	if err := ReconcileTRC20Transfer(ctx, db, "sqlite", wrongAmount.TransactionID, "TReceive", first.ID, ""); err == nil { t.Fatal("wrong amount must be rejected") }
	if err := ReconcileTRC20Transfer(ctx, db, "sqlite", valid.TransactionID, "TReceive", first.ID, ""); err != nil { t.Fatal(err) }
	if err := ClassifyTRC20Transfer(ctx, db, "sqlite", valid.TransactionID, "unmatched", "", "scanner retry"); err == nil {
		t.Fatal("a matched transfer must not be downgraded by a later classification pass")
	}
	if status, err := GetTRC20TransferStatus(ctx, db, "sqlite", valid.TransactionID); err != nil || status != "matched" {
		t.Fatalf("matched transfer status changed after classification retry: status=%q err=%v", status, err)
	}
	if err := ReconcileTRC20Transfer(ctx, db, "sqlite", valid.TransactionID, "TReceive", second.ID, ""); err == nil { t.Fatal("a matched transaction cannot be reused for another order") }
}


func TestManualOrderReconciliationRejectsWalletRechargeOwnedTransfer(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver: "sqlite", DatabaseDSN: ":memory:"})
	if err != nil { t.Fatal(err) }
	defer db.Close()
	if err := Migrate(ctx, db, "sqlite"); err != nil { t.Fatal(err) }

	product, err := CreateProduct(ctx, db, "sqlite", Product{Name: "Cross-link guard", PriceMinor: 1000, Currency: "USDT", DeliveryType: "card", Status: 1})
	if err != nil { t.Fatal(err) }
	if _, err := ImportProductKeys(ctx, db, "sqlite", product.ID, []StockSecret{{Ciphertext: "cross-link-card", Fingerprint: "cross-link-card"}}); err != nil { t.Fatal(err) }
	order, err := CreateOrder(ctx, db, "sqlite", "bot-cross-link", "user-cross-link", "chat-cross-link", product.ID, time.Hour)
	if err != nil { t.Fatal(err) }

	transfer := tron.Transfer{TransactionID: "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789", From: "TFrom", To: "TReceive", AmountAtomic: order.PaymentAmountAtomic, Decimals: 6, BlockTimestamp: time.Now().UTC().Add(time.Second).UnixMilli()}
	if _, err := RecordTRC20Transfer(ctx, db, "sqlite", transfer); err != nil { t.Fatal(err) }
	if err := FlagTRC20RechargeTransfer(ctx, db, "sqlite", transfer.TransactionID, "wallet-recharge-1", "expired wallet recharge requires review"); err != nil { t.Fatal(err) }

	if err := ReconcileTRC20Transfer(ctx, db, "sqlite", transfer.TransactionID, "TReceive", order.ID, "operator verified"); err == nil {
		t.Fatal("wallet-recharge-owned transfer must not be reassigned to an order")
	}
	items, err := ListPaymentTransactions(ctx, db, 10)
	if err != nil { t.Fatal(err) }
	if len(items) != 1 { t.Fatalf("ledger rows=%d, want 1", len(items)) }
	if items[0].Status != "reconciliation_required" || items[0].WalletRechargeID != "wallet-recharge-1" || items[0].OrderID != "" {
		t.Fatalf("wallet recharge ownership changed after rejected order reconciliation: %+v", items[0])
	}
	orders, err := ListOrders(ctx, db)
	if err != nil { t.Fatal(err) }
	if len(orders) != 1 || orders[0].Status != "pending_payment" {
		t.Fatalf("order was unexpectedly paid: %+v", orders)
	}
}


func TestManualTRC20ReconciliationRejectsRebindingReviewTransferFromAnotherOrder(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver: "sqlite", DatabaseDSN: ":memory:"})
	if err != nil { t.Fatal(err) }
	defer db.Close()
	if err := Migrate(ctx, db, "sqlite"); err != nil { t.Fatal(err) }

	product, err := CreateProduct(ctx, db, "sqlite", Product{Name: "Cross-order review guard", PriceMinor: 1000, Currency: "USDT", DeliveryType: "card", Status: 1})
	if err != nil { t.Fatal(err) }
	if _, err := ImportProductKeys(ctx, db, "sqlite", product.ID, []StockSecret{
		{Ciphertext: "cross-order-key-1", Fingerprint: "cross-order-fp-1"},
		{Ciphertext: "cross-order-key-2", Fingerprint: "cross-order-fp-2"},
	}); err != nil { t.Fatal(err) }
	first, err := CreateOrder(ctx, db, "sqlite", "bot-cross-order", "user-cross-order-1", "chat-cross-order-1", product.ID, time.Hour)
	if err != nil { t.Fatal(err) }
	second, err := CreateOrder(ctx, db, "sqlite", "bot-cross-order", "user-cross-order-2", "chat-cross-order-2", product.ID, time.Hour)
	if err != nil { t.Fatal(err) }

	transfer := tron.Transfer{
		TransactionID: "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
		From: "TFrom", To: "TReceive", AmountAtomic: first.PaymentAmountAtomic,
		Decimals: 6, BlockTimestamp: time.Now().UTC().Add(time.Second).UnixMilli(),
	}
	if _, err := RecordTRC20Transfer(ctx, db, "sqlite", transfer); err != nil { t.Fatal(err) }
	if err := ClassifyTRC20Transfer(ctx, db, "sqlite", transfer.TransactionID, "reconciliation_required", first.ID, "first order needs manual review"); err != nil { t.Fatal(err) }

	if err := ReconcileTRC20Transfer(ctx, db, "sqlite", transfer.TransactionID, "TReceive", second.ID, "operator checked transaction"); err == nil {
		t.Fatal("review transfer already associated with another order must not be rebound")
	}
	items, err := ListPaymentTransactions(ctx, db, 10)
	if err != nil { t.Fatal(err) }
	if len(items) != 1 || items[0].Status != "reconciliation_required" || items[0].OrderID != first.ID {
		t.Fatalf("existing transaction ownership changed: %+v", items)
	}
	orders, err := ListOrders(ctx, db)
	if err != nil { t.Fatal(err) }
	if len(orders) != 2 { t.Fatalf("orders=%d, want 2", len(orders)) }
	for _, order := range orders {
		if order.ID == second.ID && order.Status != "pending_payment" {
			t.Fatalf("second order was unexpectedly changed: %+v", order)
		}
	}
}

func TestClassifyTRC20TransferCannotRebindReviewOwnership(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver: "sqlite", DatabaseDSN: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Migrate(ctx, db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	product, err := CreateProduct(ctx, db, "sqlite", Product{Name: "Classification ownership guard", PriceMinor: 1000, Currency: "USDT", DeliveryType: "card", Status: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ImportProductKeys(ctx, db, "sqlite", product.ID, []StockSecret{
		{Ciphertext: "classification-key-1", Fingerprint: "classification-fp-1"},
		{Ciphertext: "classification-key-2", Fingerprint: "classification-fp-2"},
	}); err != nil {
		t.Fatal(err)
	}
	first, err := CreateOrder(ctx, db, "sqlite", "bot-classification", "user-classification-1", "chat-classification-1", product.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	second, err := CreateOrder(ctx, db, "sqlite", "bot-classification", "user-classification-2", "chat-classification-2", product.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	transfer := tron.Transfer{
		TransactionID: "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
		From: "TFrom", To: "TReceive", AmountAtomic: first.PaymentAmountAtomic,
		Decimals: 6, BlockTimestamp: time.Now().UTC().Add(time.Second).UnixMilli(),
	}
	if _, err := RecordTRC20Transfer(ctx, db, "sqlite", transfer); err != nil {
		t.Fatal(err)
	}
	if err := ClassifyTRC20Transfer(ctx, db, "sqlite", transfer.TransactionID, "reconciliation_required", first.ID, "first order needs review"); err != nil {
		t.Fatal(err)
	}

	if err := ClassifyTRC20Transfer(ctx, db, "sqlite", transfer.TransactionID, "matched", second.ID, "scanner attempted another match"); err == nil {
		t.Fatal("automatic classification must not rebind a review transfer to another order")
	}
	items, err := ListPaymentTransactions(ctx, db, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Status != "reconciliation_required" || items[0].OrderID != first.ID {
		t.Fatalf("automatic classification changed the original transfer ownership: %+v", items)
	}
	orders, err := ListOrders(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if len(orders) != 2 {
		t.Fatalf("orders=%d, want 2", len(orders))
	}
	for _, order := range orders {
		if order.ID == second.ID && order.Status != "pending_payment" {
			t.Fatalf("second order was unexpectedly paid: %+v", order)
		}
	}
}
