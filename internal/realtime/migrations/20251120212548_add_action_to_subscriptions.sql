ALTER TABLE realtime.subscription
ADD COLUMN action_filter text DEFAULT '*' CHECK (action_filter IN ('*', 'INSERT', 'UPDATE', 'DELETE'));

CREATE UNIQUE INDEX subscription_subscription_id_entity_filters_action_filter_key on realtime.subscription (subscription_id, entity, filters, action_filter);

DROP INDEX IF EXISTS "realtime"."subscription_subscription_id_entity_filters_key";
