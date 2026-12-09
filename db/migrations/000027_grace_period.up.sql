-- A renewal still unpaid when the period ends leaves the subscription in 'grace' with full access
-- until grace_until, or while a payment of the renewal or an extension is processing, at most 14 days
-- after period_end. A checkout the customer completed with a payment method that settles days later
-- leaves its payment link 'processing' until the provider reports the outcome.
--
-- The checks are added validated, in this migration's own transaction: these tables hold one row per
-- organization or per billing event, so the scan under the ALTER's lock is short, and a NOT VALID
-- check validated in the same transaction would scan under that same lock anyway.
ALTER TABLE billing.subscriptions DROP CONSTRAINT subscriptions_status_check;
ALTER TABLE billing.subscriptions ADD CONSTRAINT subscriptions_status_check
    CHECK (status IN ('active', 'trialing', 'cancelled', 'past_due', 'expired', 'grace'));

-- In grace: when grace ends, unless a processing payment holds it longer (at most 14 days after
-- period_end). After grace ended (expired, or cancelled by the owner or by deleting the organization):
-- the moment it did, so a later Resume is shortened by the grace days used. Cleared when a payment
-- ends grace or a reactivation has applied that deduction.
ALTER TABLE billing.subscriptions ADD COLUMN grace_until timestamptz;
ALTER TABLE billing.subscriptions ADD CONSTRAINT ck_subscriptions_grace_until
    CHECK (status <> 'grace' OR grace_until IS NOT NULL);

ALTER TABLE billing.payment_links DROP CONSTRAINT payment_links_status_check;
ALTER TABLE billing.payment_links ADD CONSTRAINT payment_links_status_check
    CHECK (status IN ('pending', 'paid', 'expired', 'failed', 'processing'));

ALTER TABLE billing.subscription_history DROP CONSTRAINT subscription_history_action_check;
ALTER TABLE billing.subscription_history ADD CONSTRAINT subscription_history_action_check
    CHECK (action IN ('trial', 'activate', 'upgrade', 'downgrade', 'cancel', 'resume', 'extend', 'renew',
                      'expire', 'addon_change', 'grace'));
