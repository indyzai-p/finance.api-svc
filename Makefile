COMPOSE ?= podman compose
INFRA_DIR ?= $(firstword $(wildcard ../../indyzai.infra ../indyzai.infra) ../../indyzai.infra)
DBSVC_DIR ?= $(firstword $(wildcard ../../indyzai.db-svc ../indyzai.db-svc) ../../indyzai.db-svc)
-include $(INFRA_DIR)/.env
-include $(DBSVC_DIR)/.env
-include .env
export DBSVC_FINANCE_TOKEN FINANCE_AMQP_PASSWORD GATEWAY_DOMAIN FINANCE_ENCRYPTION_KEYS FINANCE_ENCRYPTION_ACTIVE_KEY_ID FINANCE_INDEX_KEY

.PHONY: setup dbsvc up start down logs ps test build
# Creates the encryption keys once, in .env (git-ignored). Back them up: without them the encrypted
# fields cannot be read.
setup:
	@umask 077; touch .env; grep -q '^FINANCE_ENCRYPTION_KEYS=' .env || printf '\nFINANCE_ENCRYPTION_KEYS={"local-1":"%s"}\nFINANCE_ENCRYPTION_ACTIVE_KEY_ID=local-1\nFINANCE_INDEX_KEY=%s\n' "$$(openssl rand -base64 32)" "$$(openssl rand -base64 32)" >> .env
# Shared stack with MySQL, then db-svc with its MySQL server (creates the finance database and schema).
dbsvc:
	$(MAKE) -C $(DBSVC_DIR) up PROFILES=mysql
# A second make run, so that the credentials created above are read.
up: setup dbsvc
	$(MAKE) start
start:
	$(COMPOSE) up -d --build --force-recreate
down:
	$(COMPOSE) down
logs:
	$(COMPOSE) logs --tail 100 api worker
ps:
	podman ps -a --filter name='^finance-' --format 'table {{.Names}}\t{{.Status}}\t{{.Ports}}'
test:
	go test ./...
build:
	go build ./cmd/...
