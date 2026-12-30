-- ShareSub sunset. Stop new online membership orders while preserving existing
-- memberships, payment records and administrator adjustments.
UPDATE payment_settings SET enabled=false WHERE enabled;
