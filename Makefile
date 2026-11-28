MODULE  := github.com/alex/mediad

# The application reads MEDIAD_* from the environment, and the defaults it falls
# back to when they are absent — mediad:mediad for Postgres — are not what
# `make up` creates. Loading .env here means every target that talks to the
# database sees the same settings the compose stack was built with, rather than
# depending on whatever the shell happened to export. A missing .env is not an
# error: targets that need one check for it themselves.
-include .env
export

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

LDFLAGS := -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

.DEFAULT_GOAL := help
.PHONY: help up up-all down clean logs ui psql psql-temporal worker api bot all migrate config build test test-env check-commit test-db test-db-setup tidy fmt fmt-check verify vet workflowcheck replay capture inspect-histories check check-ci install-hooks

help: ## Показать справку по командам make
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) \
		| awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

## --- infrastructure -------------------------------------------------------

up: ## Запустить инфраструктуру и дождаться готовности служб
	@test -f .env || { echo "no .env — copy .env.example and fill it in"; exit 1; }
	@test -f config.yaml || touch config.yaml
	docker compose up -d --wait temporal-ui
	@echo
	@echo "Temporal Web UI:  http://localhost:8233"
	@echo "To run the application on the host: make worker / make api"
	@echo "To run everything in Docker instead: make up-all"

up-all: ## Запустить весь стек в Docker вместе с приложением
	@test -f .env || { echo "no .env — copy .env.example and fill it in"; exit 1; }
	@test -f config.yaml || touch config.yaml
	docker compose rm -sf temporal-schema-setup temporal-namespace-setup mediad-db-setup mediad-migrate 2>/dev/null || true
	docker compose up -d --build --wait mediad
	@echo
	@echo "mediad:          http://$(MEDIAD_SERVER_LISTEN)"
	@echo "Temporal Web UI: http://localhost:8233"

down: ## Остановить службы с сохранением данных
	docker compose down

clean: ## Остановить службы и удалить данные PostgreSQL и состояние Temporal
	docker compose down -v
	rm -rf ./data/postgres

logs: ## Следить за журналом сервера Temporal
	docker compose logs -f temporal

ui: ## Открыть веб-интерфейс Temporal
	open http://localhost:8233

psql: ## Открыть psql для базы приложения mediad
	psql "$$(grep -E '^MEDIAD_POSTGRES_DSN=' .env 2>/dev/null | cut -d= -f2- | tr -d '\"')"

psql-temporal: ## Открыть psql для базы Temporal
	docker compose exec postgresql psql -U $${POSTGRES_USER:-temporal} -d temporal

## --- application ----------------------------------------------------------

worker: ## Запустить обработчик Temporal в этом терминале
	go run -ldflags '$(LDFLAGS)' ./cmd/mediad worker

api: ## Запустить HTTP API и веб-интерфейс в этом терминале (порт 8081)
	go run -ldflags '$(LDFLAGS)' ./cmd/mediad api

all: ## Запустить обработчик и API в одном процессе
	go run -ldflags '$(LDFLAGS)' ./cmd/mediad all

migrate: ## Применить миграции базы данных
	go run ./cmd/mediad migrate

config: ## Вывести действующую конфигурацию со скрытыми секретами
	@go run ./cmd/mediad config

## --- development ----------------------------------------------------------

build: ## Собрать исполняемый файл в ./bin
	@mkdir -p bin
	go build -ldflags '$(LDFLAGS)' -o bin/mediad ./cmd/mediad

# Explicit test settings win; the database otherwise follows the local app.
test check-commit: export MEDIAD_TEST_DSN ?= $(MEDIAD_POSTGRES_DSN)
test check-commit: export MEDIAD_REQUIRE_REPLAY = 1
test check-commit: export MEDIAD_TEST_CHROME ?= $(shell command -v google-chrome || command -v chromium || command -v chromium-browser || { test ! -x "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" || printf '%s' "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"; })

test-env:
	@test -n "$$MEDIAD_TEST_DSN" || { echo "set MEDIAD_TEST_DSN or MEDIAD_POSTGRES_DSN in .env"; exit 1; }
	@command -v node >/dev/null || { echo "install Node.js for browser checks"; exit 1; }
	@test -n "$$MEDIAD_TEST_CHROME" && test -x "$$MEDIAD_TEST_CHROME" || { echo "set MEDIAD_TEST_CHROME to a Chrome/Chromium executable"; exit 1; }

test: check-commit ## Запустить все проверки, включая тесты с реальным qBittorrent, если задан его URL

check-commit: test-env fmt-check verify vet workflowcheck build ## Запустить проверки перед коммитом, включая тесты с реальным qBittorrent, если он настроен
	go test ./... -count=1 -race -timeout 10m

test-db-setup: ## Запустить локальный PostgreSQL и подготовить роль приложения для тестов
	@test -f .env || { echo "no .env — copy .env.example and fill it in"; exit 1; }
	docker compose up -d --wait postgresql
	docker compose run --rm mediad-db-setup

test-db: test ## Выполнить полный прогон тестов

tidy: ## Синхронизировать go.mod и go.sum
	go mod tidy

fmt: ## Отформатировать исходный код на Go
	gofmt -l -w ./cmd ./internal

fmt-check: ## Проверить форматирование Go-файлов
	@unformatted="$$(gofmt -l ./cmd ./internal)"; \
		if [ -n "$$unformatted" ]; then \
			printf 'Run make fmt and stage the formatted files:\n%s\n' "$$unformatted"; exit 1; \
		fi

verify: ## Проверить содержимое скачанных модулей
	go mod verify

vet: ## Запустить go vet
	go vet ./...

WORKFLOWCHECK := $(shell go env GOPATH)/bin/workflowcheck

workflowcheck: ## Проверить код рабочих процессов на недетерминированные вызовы
	@test -x "$(WORKFLOWCHECK)" || go install go.temporal.io/sdk/contrib/tools/workflowcheck@latest
	go vet -vettool "$(WORKFLOWCHECK)" ./...

replay: ## Воспроизвести все записанные истории на текущем коде рабочих процессов
	go test ./internal/request/ -run TestReplay -count=1 -v

capture: ## Записать истории для указанных идентификаторов (make capture IDS="a b")
	@test -n "$(IDS)" || { echo 'usage: make capture IDS="download-watcher movie-603"'; exit 2; }
	./scripts/capture-histories.sh $(IDS)

inspect-histories: ## Декодировать сохранённые истории для просмотра перед коммитом
	./scripts/inspect-history.sh 'internal/request/testdata/histories/*.json'

check: test ## Выполнить полный прогон тестов
	@echo "all checks passed"

check-ci: test ## Выполнить полный прогон тестов
	@echo "all checks passed"

# install-hooks: copy the tracked pre-commit hook into .git/hooks/ and
# make it executable. .git/hooks/ is per-clone and gitignored, so the
# hook source has to live in the tree (scripts/git-hooks/) and land in
# .git/hooks/ via this target. Run it once after `git clone`; rerun
# after pulling changes to the hook itself.
install-hooks: ## Установить хук pre-commit в .git/hooks/
	@install -m 0755 scripts/git-hooks/pre-commit .git/hooks/pre-commit
	@echo "installed .git/hooks/pre-commit"
