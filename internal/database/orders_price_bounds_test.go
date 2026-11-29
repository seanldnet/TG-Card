package database

import (
	"context"
	"testing"
	"time"

	"github.com/seanldnet/TG-Card/internal/config"
)

func TestCreateOrderRejectsProductPriceAboveCheckoutLimit(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, config.Config{DBDriver: "sqlite", DatabaseDSN: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Migrate(ctx, db, "sqlite"); err != nil {
		t.Fatal(err)
	}

	product, err := CreateProduct(ctx, db, "sqlite", Product{
		Name: "Overflow boundary",
		PriceMinor: 9_000_000_000_001,
		Currency: "USDT",
		DeliveryType: "fixed_text",
		DeliveryConfigJSON: `{"text":"test"}`,
		Status: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := CreateOrder(ctx, db, "sqlite", "bot", "user", "chat", product.ID, time.Minute); err == nil {
		t.Fatal("checkout must reject product prices above the supported maximum")
	}
}
