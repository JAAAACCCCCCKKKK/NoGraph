-- Moderation powers for the forum and chat services.
--
-- Those services do not keep a permission catalog of their own: a token's
-- powers are whatever this service says they are, so a power exercised
-- elsewhere in the platform still has to be a row here before any token can
-- be minted with it.
INSERT INTO permissions (name, description) VALUES
    ('forum.moderate',
     'Create boards, pin and lock threads, and edit or delete any thread or post in the forum.'),
    ('chat.moderate',
     'Delete any chat message and remove any member from a chat room.')
ON CONFLICT (name) DO NOTHING;
