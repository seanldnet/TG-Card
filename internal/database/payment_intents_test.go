package database

import (
	"context"
	"testing"
	"time"

	"github.com/seanldnet/TG-Card/internal/config"
)

func TestEpusdtPaymentIntentAndCallbackEventsAreIdempotent(t *testing.T) {
	ctx:=context.Background()
	db,err:=Open(ctx,config.Config{DBDriver:"sqlite",DatabaseDSN:":memory:"})
	if err!=nil{t.Fatal(err)}
	defer db.Close()
	if err:=Migrate(ctx,db,"sqlite");err!=nil{t.Fatal(err)}
	product,err:=CreateProduct(ctx,db,"sqlite",Product{Name:"GMPay product",PriceMinor:1250,Currency:"USDT",DeliveryType:"text",DeliveryConfigJSON:"{}",Status:1})
	if err!=nil{t.Fatal(err)}
	order,err:=CreateOrder(ctx,db,"sqlite","gmpay-test-bot","buyer-1","chat-1",product.ID,20*time.Minute)
	if err!=nil{t.Fatal(err)}

	first,created,err:=CreateEpusdtPaymentIntent(ctx,db,"sqlite",order.ID)
	if err!=nil{t.Fatal(err)}
	if !created{t.Fatal("first intent must be newly created")}
	second,created,err:=CreateEpusdtPaymentIntent(ctx,db,"sqlite",order.ID)
	if err!=nil{t.Fatal(err)}
	if created{t.Fatal("second intent must reuse the existing local intent")}
	claimed,err:=ClaimReservedPaymentIntent(ctx,db,"sqlite",order.ID)
	if err!=nil||!claimed{t.Fatalf("claim reserved intent: claimed=%t err=%v",claimed,err)}
	second,_,err=CreateEpusdtPaymentIntent(ctx,db,"sqlite",order.ID)
	if err!=nil{t.Fatal(err)}
	if first.ID!=second.ID||first.AmountMinor!=order.AmountMinor||second.Status!="creating"{t.Fatalf("intent not idempotent: first=%+v second=%+v",first,second)}

	if err:=UpdateEpusdtPaymentOrder(ctx,db,"sqlite",order.ID,"trade-123","https://checkout.example/pay/123",time.Now().Add(20*time.Minute).Unix());err!=nil{t.Fatal(err)}
	got,err:=GetEpusdtPaymentIntentByOrderNo(ctx,db,"sqlite",order.OrderNo)
	if err!=nil{t.Fatal(err)}
	if got.ProviderTradeID!="trade-123"||got.PaymentURL!="https://checkout.example/pay/123"||got.Status!="pending"{t.Fatalf("unexpected saved provider order: %+v",got)}
	if err:=UpdateEpusdtPaymentOrder(ctx,db,"sqlite",order.ID,"trade-456","https://checkout.example/pay/456",0);err==nil{t.Fatal("must reject replacing an existing provider trade ID")}

	event:=EpusdtPaymentEvent{OrderID:order.ID,ProviderTradeID:"trade-123",BlockTransactionID:"chain-tx-1",AmountMinor:order.AmountMinor,Status:"paid",PayloadJSON:"{}"}
	inserted,err:=RecordEpusdtPaymentEvent(ctx,db,"sqlite",event)
	if err!=nil||!inserted{t.Fatalf("first event insert: inserted=%t err=%v",inserted,err)}
	inserted,err=RecordEpusdtPaymentEvent(ctx,db,"sqlite",event)
	if err!=nil||inserted{t.Fatalf("duplicate callback must be idempotent: inserted=%t err=%v",inserted,err)}
	event.OrderID="another-order"
	if _,err:=RecordEpusdtPaymentEvent(ctx,db,"sqlite",event);err==nil{t.Fatal("same provider trade ID must not be rebound to another order")}
	if err:=SetEpusdtPaymentIntentStatus(ctx,db,"sqlite",order.ID,"paid","chain-tx-1");err!=nil{t.Fatal(err)}
	if err:=SetEpusdtPaymentIntentStatus(ctx,db,"sqlite",order.ID,"duplicate_payment","chain-tx-2");err!=nil{t.Fatal(err)}
	got,err=GetEpusdtPaymentIntentByOrderNo(ctx,db,"sqlite",order.OrderNo)
	if err!=nil{t.Fatal(err)}
	if got.Status!="paid"{t.Fatalf("paid intent must not be downgraded: %+v",got)}
}

func TestCreateEpusdtPaymentIntentRejectsCancelledOrder(t *testing.T) {
	ctx:=context.Background()
	db,err:=Open(ctx,config.Config{DBDriver:"sqlite",DatabaseDSN:":memory:"})
	if err!=nil{t.Fatal(err)}
	defer db.Close()
	if err:=Migrate(ctx,db,"sqlite");err!=nil{t.Fatal(err)}
	product,err:=CreateProduct(ctx,db,"sqlite",Product{Name:"GMPay product",PriceMinor:100,Currency:"USDT",DeliveryType:"text",DeliveryConfigJSON:"{}",Status:1})
	if err!=nil{t.Fatal(err)}
	order,err:=CreateOrder(ctx,db,"sqlite","gmpay-test-bot","buyer-2","chat-2",product.ID,time.Minute)
	if err!=nil{t.Fatal(err)}
	if err:=ClosePendingOrder(ctx,db,"sqlite",order.OrderNo);err!=nil{t.Fatal(err)}
	if _,_,err:=CreateEpusdtPaymentIntent(ctx,db,"sqlite",order.ID);err==nil{t.Fatal("cancelled order must not create a provider payment intent")}
}

func TestPaymentSettingsPersistEpusdtNotifyURL(t *testing.T) {
	ctx:=context.Background()
	db,err:=Open(ctx,config.Config{DBDriver:"sqlite",DatabaseDSN:":memory:"})
	if err!=nil{t.Fatal(err)}
	defer db.Close()
	if err:=Migrate(ctx,db,"sqlite");err!=nil{t.Fatal(err)}
	want:=PaymentSettings{TronUSDTContract:"TRON-USDT",EpusdtBaseURL:"https://gateway.example",EpusdtPID:"1000",EpusdtSecretCiphertext:"ciphertext",EpusdtEnabled:true,EpusdtNotifyURL:"https://merchant.example/api/payment/epusdt/notify"}
	if err:=SavePaymentSettings(ctx,db,"sqlite",want);err!=nil{t.Fatal(err)}
	got,err:=GetPaymentSettings(ctx,db,"sqlite");if err!=nil{t.Fatal(err)}
	if got.EpusdtNotifyURL!=want.EpusdtNotifyURL||got.EpusdtPID!=want.EpusdtPID||!got.EpusdtEnabled{t.Fatalf("payment settings mismatch: got=%+v want=%+v",got,want)}
}

func TestPaymentIntentProviderIsImmutable(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver:"sqlite", DatabaseDSN:":memory:"})
	if err != nil { t.Fatal(err) }
	defer db.Close()
	if err := Migrate(ctx, db, "sqlite"); err != nil { t.Fatal(err) }
	product, err := CreateProduct(ctx, db, "sqlite", Product{Name:"Provider selection",PriceMinor:500,Currency:"USDT",DeliveryType:"text",DeliveryConfigJSON:"{}",Status:1})
	if err != nil { t.Fatal(err) }
	order, err := CreateOrder(ctx, db, "sqlite", "provider-test-bot", "buyer-provider", "chat-provider", product.ID, 20*time.Minute)
	if err != nil { t.Fatal(err) }

	intent, created, err := CreatePaymentIntentForProvider(ctx, db, "sqlite", order.ID, "gmpay_edge")
	if err != nil { t.Fatal(err) }
	if !created || intent.Provider != "gmpay_edge" { t.Fatalf("expected new GMPay Edge intent, got created=%t intent=%+v", created, intent) }
	reused, created, err := CreatePaymentIntentForProvider(ctx, db, "sqlite", order.ID, "gmpay_edge")
	if err != nil { t.Fatal(err) }
	if created || reused.Provider != "gmpay_edge" || reused.ID != intent.ID { t.Fatalf("same provider must reuse immutable intent: %+v", reused) }
	if _, _, err := CreatePaymentIntentForProvider(ctx, db, "sqlite", order.ID, "epusdt"); err == nil {
		t.Fatal("an existing order intent must not switch from GMPay Edge to Epusdt")
	}
	got, err := GetEpusdtPaymentIntentByOrderNo(ctx, db, "sqlite", order.OrderNo)
	if err != nil { t.Fatal(err) }
	if got.Provider != "gmpay_edge" { t.Fatalf("provider snapshot was not persisted: %+v", got) }
}

func TestPaymentSettingsPersistIndependentMerchantProviders(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver:"sqlite", DatabaseDSN:":memory:"})
	if err != nil { t.Fatal(err) }
	defer db.Close()
	if err := Migrate(ctx, db, "sqlite"); err != nil { t.Fatal(err) }
	want := PaymentSettings{
		TronUSDTContract:"TRON-USDT",
		EpusdtBaseURL:"https://epusdt.example", EpusdtPID:"epu-1", EpusdtSecretCiphertext:"epu-cipher", EpusdtEnabled:true, EpusdtNotifyURL:"https://merchant.example/api/payment/epusdt/notify",
		GMPayBaseURL:"https://gmpay.example", GMPayPID:"gmpay-2", GMPaySecretCiphertext:"gmpay-cipher", GMPayEnabled:true, GMPayNotifyURL:"https://merchant.example/api/payment/gmpay/notify",
	}
	if err := SavePaymentSettings(ctx, db, "sqlite", want); err != nil { t.Fatal(err) }
	got, err := GetPaymentSettings(ctx, db, "sqlite")
	if err != nil { t.Fatal(err) }
	if got.EpusdtBaseURL != want.EpusdtBaseURL || got.EpusdtPID != want.EpusdtPID || got.EpusdtSecretCiphertext != want.EpusdtSecretCiphertext || !got.EpusdtEnabled || got.EpusdtNotifyURL != want.EpusdtNotifyURL {
		t.Fatalf("Epusdt settings mismatch: got=%+v want=%+v", got, want)
	}
	if got.GMPayBaseURL != want.GMPayBaseURL || got.GMPayPID != want.GMPayPID || got.GMPaySecretCiphertext != want.GMPaySecretCiphertext || !got.GMPayEnabled || got.GMPayNotifyURL != want.GMPayNotifyURL {
		t.Fatalf("GMPay Edge settings mismatch: got=%+v want=%+v", got, want)
	}
}

func TestPaymentTradeIDUniquenessIsScopedToProvider(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver: "sqlite", DatabaseDSN: ":memory:"})
	if err != nil { t.Fatal(err) }
	defer db.Close()
	if err := Migrate(ctx, db, "sqlite"); err != nil { t.Fatal(err) }

	product, err := CreateProduct(ctx, db, "sqlite", Product{Name: "Provider-scoped trade IDs", PriceMinor: 500, Currency: "USDT", DeliveryType: "text", DeliveryConfigJSON: "{}", Status: 1})
	if err != nil { t.Fatal(err) }
	firstOrder, err := CreateOrder(ctx, db, "sqlite", "provider-scope-bot", "buyer-one", "chat-one", product.ID, 20*time.Minute)
	if err != nil { t.Fatal(err) }
	secondOrder, err := CreateOrder(ctx, db, "sqlite", "provider-scope-bot", "buyer-two", "chat-two", product.ID, 20*time.Minute)
	if err != nil { t.Fatal(err) }

	if _, _, err := CreatePaymentIntentForProvider(ctx, db, "sqlite", firstOrder.ID, "epusdt"); err != nil { t.Fatal(err) }
	if _, _, err := CreatePaymentIntentForProvider(ctx, db, "sqlite", secondOrder.ID, "gmpay_edge"); err != nil { t.Fatal(err) }
	for _, orderID := range []string{firstOrder.ID, secondOrder.ID} {
		claimed, err := ClaimReservedPaymentIntent(ctx, db, "sqlite", orderID)
		if err != nil || !claimed {
			t.Fatalf("claim reserved payment intent for %s: claimed=%t err=%v", orderID, claimed, err)
		}
	}

	const sharedTradeID = "merchant-trade-123"
	if err := UpdateEpusdtPaymentOrder(ctx, db, "sqlite", firstOrder.ID, sharedTradeID, "https://epusdt.example/pay/1", 0); err != nil {
		t.Fatalf("Epusdt trade ID should be accepted: %v", err)
	}
	if err := UpdateEpusdtPaymentOrder(ctx, db, "sqlite", secondOrder.ID, sharedTradeID, "https://gmpay.example/pay/2", 0); err != nil {
		t.Fatalf("the same trade ID from a different provider must be accepted: %v", err)
	}

	first, err := GetEpusdtPaymentIntentByOrderNo(ctx, db, "sqlite", firstOrder.OrderNo)
	if err != nil { t.Fatal(err) }
	second, err := GetEpusdtPaymentIntentByOrderNo(ctx, db, "sqlite", secondOrder.OrderNo)
	if err != nil { t.Fatal(err) }
	if first.ProviderTradeID != sharedTradeID || second.ProviderTradeID != sharedTradeID || first.Provider == second.Provider {
		t.Fatalf("provider-scoped trade IDs were not preserved: first=%+v second=%+v", first, second)
	}
}
