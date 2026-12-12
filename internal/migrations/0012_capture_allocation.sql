ALTER TABLE local_entitlements ADD COLUMN quantity BIGINT;
ALTER TABLE local_entitlements ADD COLUMN reversed_quantity BIGINT;
UPDATE local_entitlements SET quantity=q.quantity,
  reversed_quantity=CASE WHEN reversed_at IS NULL THEN 0 ELSE q.quantity END
FROM approved_quotes q WHERE q.purchase_id=local_entitlements.purchase_id;
ALTER TABLE local_entitlements ALTER COLUMN quantity SET NOT NULL;
ALTER TABLE local_entitlements ALTER COLUMN reversed_quantity SET DEFAULT 0;
ALTER TABLE local_entitlements ALTER COLUMN reversed_quantity SET NOT NULL;
ALTER TABLE local_entitlements ADD CHECK (quantity > 0 AND reversed_quantity >= 0 AND reversed_quantity <= quantity);
CREATE OR REPLACE VIEW active_local_entitlements AS
SELECT e.* FROM local_entitlements e
WHERE e.reversed_at IS NULL AND e.reversed_quantity < e.quantity AND NOT EXISTS (
  SELECT 1 FROM stripe_disputes d JOIN payment_attempts a ON a.id=d.payment_attempt_id
  WHERE a.purchase_id=e.purchase_id AND d.status NOT IN ('won','warning_closed','prevented')
);
