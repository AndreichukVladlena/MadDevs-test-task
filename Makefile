GO_IMAGE := $(shell awk 'NR == 1 {print $$2}' Dockerfile)
GOFMT := docker run --rm --name payments-fmt-$$$$ -v "$(CURDIR)/cmd:/src/cmd" -v "$(CURDIR)/internal:/src/internal" -w /src $(GO_IMAGE) gofmt

.PHONY: up env config down smoke fmt vet test check

up: config
	@test -f db/migrate.sh || { echo "Для запуска нужен db/migrate.sh из этапа 4Б" >&2; exit 1; }
	docker compose up --build --wait --wait-timeout 120

env:
	@sh scripts/init-env.sh

config: env
	docker compose config --quiet
	@docker compose config --environment | awk -F= '\
	    $$1=="SHOP_BUYER_TOKEN" {buyer=tolower($$2)} \
	    $$1=="MOCK_TEST_TOKEN" {controller=tolower($$2)} \
	    $$1=="MOCK_SERVICE_TOKEN" {service=tolower($$2)} \
	    $$1=="MOCK_WEBHOOK_SECRET" {webhook=tolower($$2)} \
	    $$1=="SHOP_OPS_TOKEN" {ops=tolower($$2)} \
	    END { \
	        if (!buyer || buyer==controller) {print "Проверьте разные токены покупателя и контроллера"; exit 1} \
	        if (length(ops)!=64 || ops !~ /^[0-9a-f]+$$/) {print "SHOP_OPS_TOKEN должен содержать 32 байта в hex"; exit 1} \
	        if (ops==buyer || ops==controller || ops==service || ops==webhook) {print "SHOP_OPS_TOKEN должен отличаться от остальных токенов и секрета вебхука"; exit 1} \
	    }'

down:
	docker compose down

smoke:
	@sh scripts/smoke.sh

fmt:
	$(GOFMT) -w cmd internal

vet:
	docker build --output type=cacheonly --target vet .

test:
	docker build --output type=cacheonly --target test --no-cache-filter test .

check: vet test
	@files=$$($(GOFMT) -l cmd internal) || exit 1; \
	if [ -n "$$files" ]; then echo "$$files"; echo "Выполните make fmt"; exit 1; fi
