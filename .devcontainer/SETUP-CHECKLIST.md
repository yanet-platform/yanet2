# Devcontainer Setup Checklist

Используйте этот чеклист для правильной настройки devcontainer.

## First-Time Setup

### On Host Machine

- [ ] Установлен [Docker](https://docs.docker.com/get-docker/)
- [ ] Установлен [VS Code](https://code.visualstudio.com/)
- [ ] Установлен [Dev Containers extension](https://marketplace.visualstudio.com/items?itemName=ms-vscode-remote.remote-containers)
- [ ] Пересобрать базовый образ: `just dbuild-cnt`

### In VS Code

- [ ] Открыть проект в VS Code
- [ ] Нажать `F1` → `Dev Containers: Reopen in Container`
- [ ] Дождаться завершения инициализации контейнера
- [ ] Post-create скрипт выполнен успешно
- [ ] Git submodules инициализированы

### In Devcontainer

- [ ] Go работает: `go version` (должен быть 1.24.13)
- [ ] Rust работает: `rustc --version`
- [ ] Clang работает: `clang-19 --version`
- [ ] Meson работает: `meson --version`
- [ ] Just работает: `just --version`
- [ ] Make работает: `make --version`
- [ ] Protobuf работает: `protoc --version`

## Build Test

- [ ] Настроить окружение: `just setup`
- [ ] Собрать проект: `just build`
- [ ] Собрать CLI: `make cli`
- [ ] Собрать dataplane: `make dataplane`

## Test Run

- [ ] Запустить unit тесты: `just test`
- [ ] Запустить функциональные тесты: `just test-all`
- [ ] ПроверитьCoverage: `just coverage` (опционально)

## Port Forwarding

Проверьте, что порты forwarding-ятся (откройте в браузере):
- [ ] http://localhost:8080 (Web UI)
- [ ] http://localhost:9090 (Metrics)
- [ ] Проверьте gRPC порт: `nc -zv localhost 50051`

## VS Code Extensions

Проверьте, что расширения установлены (в bottom-left corner → Extensions):
- [ ] C/C++
- [ ] Rust Analyzer
- [ ] Go
- [ ] Justfile

## Troubleshooting

Если что-то не работает:

1. Пересоздайте контейнер:
   - `F1` → `Dev Containers: Rebuild Container`

2. Пересоберите базовый образ:
   - На хосте: `just dbuild-cnt`

3. Проверьте Docker:
   - `docker ps` - контейнер должен быть running
   - `docker images` - должен быть yanet2-dev:latest

4. Очистите кэш Go:
   - `rm -rf /tmp/gocache/*`
   - `rm -rf /tmp/gomodcache/*`

5. Удалите и пересоздайте build директорию:
   - `rm -rf build`
   - `just setup`

## Next Steps

После успешной настройки:

- Прочитайте [.devcontainer/README.md](README.md) полное руководство
- Изучите [Justfile](../Justfile) для доступных команд
- Добавьте [EXAMPLES.md](EXAMPLES.md) конфигурации при необходимости

## Getting Help

- Документация: [.devcontainer/README.md](README.md)
- Быстрые команды: [QUICK-REFERENCE.md](QUICK-REFERENCE.md)
- Примеры: [EXAMPLES.md](EXAMPLES.md)
- GitHub Issues для багов и предложений
