DROP TRIGGER IF EXISTS profiles_refuse_forgotten_actor ON profiles;
DROP FUNCTION IF EXISTS refuse_forgotten_actor();
DROP FUNCTION IF EXISTS lock_actor(UUID);
DROP TABLE IF EXISTS forgotten_actors;
