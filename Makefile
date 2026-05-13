# WhatsApp MCP — common operations
#
# Quick reference:
#   make up        - Start the bridge (Docker, no tunnel)
#   make tunnel    - Start the bridge + Cloudflare quick tunnel
#   make down      - Stop containers (keep data)
#   make logs      - Tail bridge logs
#   make mcp       - Wire Claude Desktop to this bridge
#   make doctor    - Run the diagnostic checks (curl /admin/api/doctor)
#   make native    - Run the native installer
#   make rebuild   - Force-rebuild the Docker image

.DEFAULT_GOAL := help

ADMIN_USER ?= admin
ADMIN_PASS ?= changeme
PORT ?= 8080

.PHONY: help
help:
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "} {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}' \
	  || awk '/^[a-zA-Z_-]+:/{print "  " $$1}' $(MAKEFILE_LIST) | sort -u

.PHONY: up
up: ## Start the bridge (Docker, no tunnel)
	docker compose up -d
	@echo "Admin UI: http://localhost:$(PORT)/admin  (user: $(ADMIN_USER))"

.PHONY: tunnel
tunnel: ## Start the bridge + Cloudflare quick tunnel
	docker compose --profile tunnel up -d
	@sleep 3
	@echo "Cloudflared logs (look for the trycloudflare.com URL):"
	@docker compose logs cloudflared --tail=30 || true

.PHONY: down
down: ## Stop containers (data preserved)
	docker compose down

.PHONY: reset
reset: ## Stop containers AND delete the SQLite volume (destructive)
	docker compose down -v

.PHONY: logs
logs: ## Tail bridge logs
	docker compose logs -f whatsapp-bridge

.PHONY: tunnel-url
tunnel-url: ## Print the active cloudflared tunnel URL from its logs
	@docker compose logs cloudflared 2>/dev/null | grep -oE 'https://[a-z0-9-]+\.trycloudflare\.com' | tail -1 || echo "(cloudflared not running — start with 'make tunnel')"

.PHONY: mcp
mcp: ## Wire Claude Desktop config to this repo
	python3 scripts/install_mcp.py --repo-root "$$(pwd)" --client claude

.PHONY: doctor
doctor: ## Run the diagnostic checks
	@curl -fsS -u $(ADMIN_USER):$(ADMIN_PASS) "http://localhost:$(PORT)/admin/api/doctor" | python3 -m json.tool || echo "(bridge not reachable on :$(PORT))"

.PHONY: status
status: ## Health snapshot
	@curl -fsS -u $(ADMIN_USER):$(ADMIN_PASS) "http://localhost:$(PORT)/admin/api/health" | python3 -m json.tool || echo "(bridge not reachable on :$(PORT))"

.PHONY: native
native: ## Run the native installer (no Docker)
	./install.sh

.PHONY: rebuild
rebuild: ## Rebuild the bridge image from scratch
	docker compose build --no-cache whatsapp-bridge

.PHONY: shell
shell: ## Open a shell inside the bridge container
	docker compose exec whatsapp-bridge sh
