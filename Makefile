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
	    END {if (!buyer || buyer==controller) {print "Проверьте разные токены покупателя и контроллера"; exit 1}}'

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
