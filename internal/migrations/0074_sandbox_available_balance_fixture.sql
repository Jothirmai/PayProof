ALTER TABLE managed_sandbox_card_fixtures DROP CONSTRAINT managed_sandbox_card_fixtures_fixture_check;
ALTER TABLE managed_sandbox_card_fixtures ADD CHECK (fixture IN ('decline','pending_refund','appeal','late_refund','available_balance'));
