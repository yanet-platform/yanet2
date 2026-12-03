# YANET Development Container

Эта директория содержит конфигурацию для VS Code Dev Containers, которая позволяет разрабатывать YANET в изолированной, преднастроенной среде.

## 🚀 Быстрый старт

### 1. Первичная настройка (один раз на хост-машине)

Перед запуском devcontainer необходимо собрать базовый Docker образ:

```bash
# Из корня репозитория выполните:
just dbuild-cnt
```

Эта команда соберёт образ `yanet2-dev:latest` на основе `.github/workflows/Dockerfile.base.dev`, который уже содержит все необходимые зависимости (Go 1.24.13, Rust, clang-19, meson, just и т.д.).

### 2. Запуск devcontainer

Выберите один из способов:

**VS Code:**
1. Откройте проект в VS Code
2. Убедитесь, что установлен [Dev Containers extension](https://marketplace.visualstudio.com/items?itemName=ms-vscode-remote.remote-containers)
3. Нажмите `F1` или `Ctrl+Shift+P`
4. Выберите `Dev Containers: Reopen in Container`

**GitHub Codespaces:**
- Просто откройте репозиторий в GitHub Codespaces

### 3. Первый запуск внутри devcontainer

После старта контейнера автоматически выполнится `post-create.sh`, который:
- Проверит установленные инструменты
- Инициализирует git submodules

Затем выполните:

```bash
# Настроить окружение сборки
just setup

# Собрать проект
just build
```

## 📦 Что включено в devcontainer

### Предустановленные инструменты
- **Go 1.24.13** — для control plane и API
- **Rust stable** — для CLI инструментов
- **Clang 19** — для C/C++ (dataplane)
- **Meson** — основная система сборки
- **Just** — командный раннер (см. `just --list`)
- **Make** — для сборки CLI и dataplane
- **Protobuf** — для работы с .proto файлами
- **Clang-format 19** и **Clang-tidy 19** — для форматирования и линтинга C/C++

### VS Code расширения
- C/C++ Extension Pack
- Rust Analyzer
- Go extension
- Protocol Buffers support
- Makefile Tools
- GitHub Copilot
- GitLens
- Coverage Gutters
- EditorConfig
- ShellCheck
- YAML support

## 🛠️ Рабочий процесс

### Основные команды сборки

```bash
# Полная сборка проекта (Go + Meson)
just build

# Отладочная сборка с санитайзерами
just build-debug

# Настройка окружения сборки
just setup

# Настройка с поддержкой покрытия
just setup true  # COVERAGE_MODE=true
```

### Тестирование

```bash
# Запуск всех unit тестов
just test

# Unit + функциональные тесты
just test-all

# Генерация отчёта покрытия
just coverage

# Запуск конкретного теста с Meson
cd build
meson test --print-errorlogs <test_name>
```

### Сборка отдельных компонентов

```bash
# Все CLI инструменты (Rust)
make cli

# Установка CLI
make cli-install

# Dataplane (C/C++)
make dataplane

# Control Plane (Go)
cd controlplane && go build

# API (Go)
cd api && go build
```

### Код-стайл и линтинг

```bash
# Проверить код с clang-tidy
just tidy path/to/file.c

# Отформатировать код с clang-format
just bloody path/to/file.c

# Протобуф линтинг (вне контейнера)
make proto-lint
```

### Docker команды из Justfile

Эти команды предназначены для CI, но также работают внутри devcontainer:

```bash
# Сборка внутри контейнера
just dbuild

# Запуск тестов в Docker
just dtest

# Генерация покрытия в Docker
just dcoverage

# Сборка deb пакетов
just ddeb

# Запуск fuzzing
# just dfuzz <module_name>
```

## 📁 Структура проекта

```
.
├── .devcontainer/          # Конфигурация devcontainer
│   ├── devcontainer.json   # Основная конфигурация
│   ├── post-create.sh      # Скрипт инициализации
│   └── README.md           # Этот файл
├── api/                    # Go API и gRPC сервисы
├── cli/                    # Rust CLI инструменты
├── controlplane/           # Go control plane
├── dataplane/              # C/C++ dataplane (DPDK)
├── modules/                # YANET модули (acl, nat64, etc)
├── operators/              # Операторы (route, pipeline)
├── devices/                # Устройства (vlan, plain)
├── common/                 # Общие библиотеки
├── tests/                  # Тесты
├── build/                  # Meson build directory (создаётся после just setup)
└── justfile                # Основные команды проекта
```

## 🔧 Конфигурация

### Порты

Следующие порты автоматически forwarding-ятся из devcontainer:

- **8080** — Web UI
- **9090** — Metrics (Prometheus)
- **50051** — gRPC API

### Переменные окружения

```bash
GOCACHE=/tmp/gocache          # Кэш сборки Go
GOMODCACHE=/tmp/gomodcache    # Кэш модулей Go
```

### Capabilities

Контейнер запускается с `--privileged`, что необходимо для работы с DPDK и сетевыми устройствами.

## 🧪 Работа с DPDK

Для полноценной работы с DPDK в devcontainer используются следующие настройки:

1. **Privileged mode** — доступ к сетевым устройствам и PCI
2. **Huge pages** — могут требовать дополнительной настройки на хосте
3. **VFIO/UIO модули** — доступны в контейнере

### Ограничения

- Без реальных сетевых карт DPDK может работать в режиме эмуляции
- Huge pages в контейнере могут отличаться от хоста
- Производительность DPDK в виртуализованной среде ограничена

## 🐛 Траблшутинг

### Сборка не работает

```bash
# Убедитесь, что build директория существует
just setup

# Или пересоздайте её
rm -rf build
just setup
```

### Git submodules отсутствуют

```bash
git submodule update --init --recursive
```

### Не работает `just`

Убедитесь, что все зависимости установлены в базовом образе:

```bash
# Пересоберите образ на хосте
just dbuild-cnt

# Затем пересоздайте контейнер в VS Code
```

### Нет подключения к сети

Проверьте, что контейнер запущен с правильными capabilities:

```bash
# В .devcontainer/devcontainer.json должно быть:
"runArgs": [
  "--cap-add=SYS_PTRACE",
  "--security-opt", "seccomp=unconfined",
  "--privileged"
]
```

### Кэш Go не используется

Убедитесь, что `GOCACHE` и `GOMODCACHE` установлены:

```bash
echo $GOCACHE          # Должно быть /tmp/gocache
echo $GOMODCACHE       # Должно быть /tmp/gomodcache
```

## 📚 Дополнительные ресурсы

- [Основной README](../README.md)
- [Justfile](../justfile) — все доступные команды
- [Makefile](../Makefile) — команды для CLI и dataplane
- [Dev Containers Documentation](https://code.visualstudio.com/docs/devcontainers/containers)
- [DPDK Documentation](https://doc.dpdk.org/)

## 🔗 Полезные команды для быстрой навигации

```bash
# Показать все команды just
just --list

# Показать make цели
make help

# Сборка с coverage
just setup true && just coverage

# Отформатировать все C файлы в директории
find . -name '*.c' -o -name '*.cc' | xargs just bloody

# Проверить все с clang-tidy
find . -name '*.c' -o -name '*.cc' | xargs just tidy
```

## 🤝 Вклад и поддержка

Если у вас есть вопросы или предложения по улучшению devcontainer:
1. Проверьте этот README
2. Посмотрите основной [CONTRIBUTING.md](../CONTRIBUTING.md)
3. Откройте issue на GitHub
