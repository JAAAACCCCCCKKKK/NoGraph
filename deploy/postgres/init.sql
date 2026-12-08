-- Runs once, when the Postgres volume is first initialised. Both deployments
-- mount it into /docker-entrypoint-initdb.d: docker-compose.yml directly, and
-- the K3s manifests in deploy/k3s through the kustomization beside this file.
--
-- Each service owns its own database: no service reads another's tables, and
-- anything one needs from another it asks for over gRPC. The auth database is
-- created by the image itself, from POSTGRES_DB.
--
-- All three are owned by the one role both deployments configure. Giving each
-- service a role with access to its own database only would keep a
-- compromised service out of the other two; neither deployment does that yet.
CREATE DATABASE nograph_forum;
CREATE DATABASE nograph_chat;
