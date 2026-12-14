-- Provider trade identifiers are unique within a merchant provider, not globally.
DROP INDEX IF EXISTS idx_epusdt_payment_intents_trade_id;
CREATE UNIQUE INDEX idx_epusdt_payment_intents_provider_trade_id
    ON epusdt_payment_intents(provider, provider_trade_id)
    WHERE provider_trade_id <> '';
