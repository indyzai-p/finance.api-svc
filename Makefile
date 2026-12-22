COMPOSE ?= podman compose
INFRA_DIR ?= $(firstword $(wildcard ../../indyzai.infra ../indyzai.infra) ../../indyzai.infra)
DBSVC_DIR ?= $(firstword $(wildcard ../../indyzai.db-svc ../indyzai.db-svc) ../../indyzai.db-svc)
-include $(INFRA_DIR)/.env
-include $(DBSVC_DIR)/.env
-include .env
export DBSVC_FINANCE_TOKEN FINANCE_AMQP_PASSWORD GATEWAY_DOMAIN

.PHONY: dbsvc up start down logs ps test build
# Shared stack with MySQL, then db-svc with its MySQL server (creates the finance database and schema).
dbsvc:
	$(MAKE) -C $(DBSVC_DIR) up PROFILES=mysql
# A second make run, so that the credentials created above are read.
up: dbsvc
	$(MAKE) start
start:
	$(COMPOSE) up -d --build --force-recreate
down:
	$(COMPOSE) down
logs:
	$(COMPOSE) logs --tail 100 api accounting
ps:
	podman ps -a --filter name='^finance-' --format 'table {{.Names}}\t{{.Status}}\t{{.Ports}}'
test:
	go test ./...
build:
	go build ./cmd/...
