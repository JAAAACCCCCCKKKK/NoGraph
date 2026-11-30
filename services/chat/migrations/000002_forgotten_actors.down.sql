DROP TRIGGER IF EXISTS room_members_refuse_forgotten_actor ON room_members;
DROP FUNCTION IF EXISTS refuse_forgotten_actor();
DROP FUNCTION IF EXISTS lock_actor(UUID);
DROP TABLE IF EXISTS forgotten_actors;
