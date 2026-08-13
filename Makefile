TARGET ?= http://localhost:8080
CHAOS  := $(TARGET)/admin/chaos

.PHONY: help
help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-22s\033[0m %s\n", $$1, $$2}'

# --- docker -----------------------------------------------------------------

.PHONY: up
up: ## App + loadgen + Bindplane-managed collector (needs .env)
	docker compose up --build -d

.PHONY: logs
logs: ## Tail the collector
	docker compose logs -f collector

.PHONY: down
down: ## Stop everything and remove volumes
	docker compose down -v

# --- demo controls ----------------------------------------------------------

.PHONY: chaos
chaos: ## Show current chaos dials
	@curl -s $(CHAOS) | python3 -m json.tool

.PHONY: chaos-reset
chaos-reset: ## Back to healthy baseline
	@curl -sX POST $(CHAOS) -d '{"error_rate":0.08,"pii_rate":0.15,"panic_rate":0.02,"noise_logs_per_request":3,"extra_latency_ms":0,"high_cardinality":false}' | python3 -m json.tool

.PHONY: chaos-noise
chaos-noise: ## Flood the pipeline with DEBUG noise (filter/sample demo)
	@curl -sX POST $(CHAOS) -d '{"noise_logs_per_request":60}' | python3 -m json.tool

.PHONY: chaos-pii
chaos-pii: ## Leak PII on every request (masking demo)
	@curl -sX POST $(CHAOS) -d '{"pii_rate":1.0}' | python3 -m json.tool

.PHONY: chaos-errors
chaos-errors: ## Half of all orders fail, with stack traces
	@curl -sX POST $(CHAOS) -d '{"error_rate":0.5,"panic_rate":0.25}' | python3 -m json.tool

.PHONY: chaos-slow
chaos-slow: ## Add 1.5s to every payment (latency histogram demo)
	@curl -sX POST $(CHAOS) -d '{"extra_latency_ms":1500}' | python3 -m json.tool

.PHONY: chaos-cardinality
chaos-cardinality: ## Attach customer_id to metrics (cardinality demo)
	@curl -sX POST $(CHAOS) -d '{"high_cardinality":true}' | python3 -m json.tool
