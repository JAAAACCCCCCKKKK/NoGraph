-- Runs once, when the Postgres volume is first initialised.
--
-- Each service owns its own database: no service reads another's tables, and
-- anything one needs from another it asks for over gRPC. The auth database is
-- created by the image itself, from POSTGRES_DB.
--
-- All three are owned by the one role the compose file configures, which is
-- fine on a laptop. A real deployment should give each service its own role
-- with access to its own database only.
CREATE DATABASE nograph_forum;
CREATE DATABASE nograph_chat;
