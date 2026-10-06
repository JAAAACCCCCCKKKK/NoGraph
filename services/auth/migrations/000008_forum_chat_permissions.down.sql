-- Grants go with the catalog rows: user_permissions and token_permissions
-- both cascade on permission_id.
DELETE FROM permissions WHERE name IN ('forum.moderate', 'chat.moderate');
