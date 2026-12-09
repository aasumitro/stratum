-- The code before this migration knows neither value: a subscription in grace becomes past_due, which
-- that code expires at its next check, and a processing payment link becomes pending again, so a
-- payment that still arrives is applied. FORCE ROW LEVEL SECURITY binds a migrator that owns the
-- tables but is not a superuser, so it is lifted for these updates.
ALTER TABLE billing.subscriptions NO FORCE ROW LEVEL SECURITY;
ALTER TABLE billing.payment_links NO FORCE ROW LEVEL SECURITY;
UPDATE billing.subscriptions SET status = 'past_due', updated_at = now() WHERE status = 'grace';
UPDATE billing.payment_links SET status = 'pending' WHERE status = 'processing';
ALTER TABLE billing.payment_links FORCE ROW LEVEL SECURITY;
ALTER TABLE billing.subscriptions FORCE ROW LEVEL SECURITY;

-- A grace history row records a state the older code cannot show.
DELETE FROM billing.subscription_history WHERE action = 'grace';

ALTER TABLE billing.subscription_history DROP CONSTRAINT subscription_history_action_check;
ALTER TABLE billing.subscription_history ADD CONSTRAINT subscription_history_action_check
    CHECK (action IN ('trial', 'activate', 'upgrade', 'downgrade', 'cancel', 'resume', 'extend', 'renew',
                      'expire', 'addon_change'));

ALTER TABLE billing.payment_links DROP CONSTRAINT payment_links_status_check;
ALTER TABLE billing.payment_links ADD CONSTRAINT payment_links_status_check
    CHECK (status IN ('pending', 'paid', 'expired', 'failed'));

ALTER TABLE billing.subscriptions DROP CONSTRAINT ck_subscriptions_grace_until;
ALTER TABLE billing.subscriptions DROP COLUMN grace_until;
ALTER TABLE billing.subscriptions DROP CONSTRAINT subscriptions_status_check;
ALTER TABLE billing.subscriptions ADD CONSTRAINT subscriptions_status_check
    CHECK (status IN ('active', 'trialing', 'cancelled', 'past_due', 'expired'));
