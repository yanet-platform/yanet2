# Review Report: PR #2154 — fix(dataplane): bound packet recirculation

**Head SHA:** 9b39a8d32f5f0410bb3023467ef3ad5497bd29d0
**Branch:** fix/2051-recirc
**Verdict: CHANGES REQUESTED**

---

## Summary

Three parallel reviews were conducted:
- **C reviewer** (reviewer-c): APPROVED — 10 notes, no blocking defects
- **Go/test reviewer** (reviewer-go): CHANGES REQUESTED — 3 blocking, 7 non-blocking
- **Architect** (architect): APPROVED — 10 notes, no blocking defects

The C dataplane and architecture are solid: ABI bump, detach pattern, lazy-init budget, counter registration, and struct layout changes are all correct. However, the Go/test layer has 3 blocking issues related to error handling and test naming conventions that must be fixed before merge.

---

## Blocking Findings (3)

### B1. realPgrepRunner silently swallows all pgrep errors
**File:** tests/functional/framework/qemu.go:1281
**Reviewer:** reviewer-go

`realPgrepRunner` silently swallows all pgrep errors (not just exit code 1), losing the `Warnf` diagnostic the old code had. In a CI environment without pgrep, `realPgrepRunner` returns empty string, `checkForExistingVMRun` returns nil, and two tests launch QEMU with the same VM name.

**Scenario:** CI without pgrep → silent failure → duplicate QEMU instances → test flakiness or resource conflicts.

### B2. Test naming convention violation: Test_ prefix with underscore
**File:** modules/decap/tests/functional/decap_test.go:742,940
**Reviewer:** reviewer-go

`Test_` prefix with underscore after `Test` violates the `Test<Subject>_<Case>` convention used by all other tests in these files. 6+ tests are affected.

**Scenario:** Code review fails convention check; test names are inconsistent with the rest of the file. Reviewer cannot filter subtests by case description.

### B3. Missing doc comment and non-self-describing test name
**File:** bindings/go/dataplane_ut/dataplane_ut_test.go:41
**Reviewer:** reviewer-go

`TestNewHarnessRejectsInvalidPacketRecircLimit` does not follow `Test_<WhatToTest>_<Case>` convention, missing 'verifies that' doc comment, subtest names (`limit_3`, `limit_257`) are not self-describing.

**Scenario:** Convention violation flagged by testctx/stylelint checks; reviewer cannot filter subtests by case description.

---

## Non-Blocking Findings (17 unique, de-duplicated)

### Architecture & C dataplane (from reviewer-c + architect, de-duplicated)

**N1. econtext.h: ADDR_OF_NONNULL on counter handle**
**File:** lib/controlplane/config/econtext.h:37-42
**Reviewers:** architect, reviewer-c

`device_entry_ectx_count_recirc_drop` обращается к счётчику через `ADDR_OF_NONNULL`. При нормальной инициализации хэндл валиден (cp_device_init проверяет COUNTER_INVALID и откатывается с ошибкой). При повреждении конфигурации (частичная инициализация) разыменование возможно. Тест `recirc_drop_counts_full_packet` подтверждает корректность пути. Замечание.

**N2. YAML parser vs dataplane_ut: different min limits**
**File:** dataplane/config.c:241-248
**Reviewers:** architect, reviewer-c

Парсер YAML использует `PACKET_RECIRC_LIMIT_MIN` (4) как нижнюю границу, но dataplane_ut дополнительно разрешает 0 (означает `PACKET_RECIRC_LIMIT_DEFAULT`). Согласовано: 0 выбирается только в Go-враппере и dataplane_ut, YAML-парсер требует 4..256. Копирование в dataplane.c использует `config->packet_recirc_limit` без проверки диапазона, но парсер уже валидирует. Замечание.

**N3. worker_clone_packet: third argument added, ABI bump 17→18**
**File:** lib/dataplane/worker/worker.h:9-14
**Reviewers:** architect, reviewer-c

`worker_clone_packet` теперь принимает третий аргумент `packet_recirc_limit`. Все in-tree вызовы (mirror, unrdup) обновлены. Тестовые вызовы в `worker_clone_test.c` также обновлены. Внешние .so плагины со старой сигнатурой (2 аргумента) не загрузятся из-за `YANET_MODULE_ABI_VERSION` несовпадения (17 vs 18). Корректно. Замечание.

**N4. Lazy-init recirc budget via packet_recirc_try_redirect**
**File:** lib/dataplane/packet/packet.h:65-70
**Reviewers:** architect, reviewer-c

`packet_recirc_init` вызывает `packet_recirc_try_redirect` с lazy-инициализацией. Поле `recirc_remaining` обнуляется при `worker_packet_alloc` (memset 0), `recirc_initialized` тоже 0. Первая попытка redirect инициализирует бюджет. Корректность lazy-init подтверждена тестом `test_redirect_initializes_remaining_budget`. Замечание.

**N5. detach pattern in pipeline_round.c**
**File:** lib/dataplane/worker/pipeline_round.c:81-98
**Reviewers:** architect, reviewer-c

Паттерн detach (`struct packet_front active = *schedule; packet_front_init(schedule)`) корректно разделяет обрабатываемый пакетный фронт и инбокс для перенаправленных пакетов. Без detach перенаправленные пакеты попадали бы в тот же фронт, вызывая неконтролируемый рост в пределах одного обхода. С detach они накапливаются в инбоксе и обрабатываются на следующей итерации `while(1)`, ограниченные recirc budget. Архитектурно корректно. Замечание.

**N6. Three-place counter registration (schema → dataplane → controlplane)**
**File:** lib/controlplane/config/cp_device.c:247-258,335-346
**Reviewers:** architect, reviewer-c

Регистрация счётчиков `input_recirc_drop` и `output_recirc_drop` корректно размещена в C-слое, `cp_device_entry` struct дополнена полем `counter_packet_recirc_drop`, `econtext.c` копирует хэндл через `SET_OFFSET_OF`. Трёхточечная интеграция выполнена. Go-враппер `DeviceCounters` в dataplane_ut получает доступ по имени. Замечание.

**N7. packet_recirc_limit storage and propagation**
**File:** lib/dataplane/config/zone.h:120
**Reviewers:** architect, reviewer-c

`packet_recirc_limit` хранится в `dp_config` (zone.h), копируется из config в `dataplane_init` (dataplane.c:511), устанавливается по умолчанию в `dp_storage_init` (bootstrap.c) и копируется в `module_ectx` в `module_ectx_create` (econtext.c:114). Fuzzing инициализирует `PACKET_RECIRC_LIMIT_DEFAULT`. Все пути инициализации покрыты. Замечание.

**N8. recirc_drop counter uses full packet length (rte_pktmbuf_pkt_len)**
**File:** lib/controlplane/config/econtext.h:32-34
**Reviewers:** architect, reviewer-c

Счётчик recirc_drop учитывает полный размер пакета (`rte_pktmbuf_pkt_len`, все сегменты), в отличие от `packet_front` который использует `data_len` первого сегмента. Документировано в комментарии к `device_entry_ectx_count_recirc_drop` и протестировано (`test_recirc_drop_counts_full_packet`). Замечание.

**N9. Go packet.Info() with bytes.Clone prevents use-after-free**
**File:** common/go/dataplane/packet.go:138
**Reviewers:** architect, reviewer-c

Интеграция Go `packet.Info()` с `bytes.Clone(data.Payload)` предотвращает use-after-free: после `packet.Free()` исходный mbuf освобождается, а Info хранит независимую копию. Тест в `packet_test.go` проверяет это через `clear(packetData.Payload)` после Free. Архитектурно корректно, но добавляет аллокацию на каждый вызов `Info()`. Замечание.

**N10. ABI version bump 17→18 with struct size changes**
**File:** lib/dataplane/config/plugin_abi_assert.h:31,40-44
**Reviewers:** architect, reviewer-c

ABI version bump корректно сопровождает изменения размеров struct: `packet` (48→56), `module_ectx` (184→192), добавление `device_entry_ectx` static_assert (216, новый). `dp_config` размер не изменился (1184) — `packet_recirc_limit` (uint16_t) занял 2 байта padding. Все статические ассерты обновлены. Согласно AGENTS.md, при изменении layout нужен `go clean -cache` и удаление `/dev/hugepages/yanet*`. Замечание.

### Go/test layer (from reviewer-go, non-blocking)

**N11. regexpMatch defined in production file but only used by tests**
**File:** tests/functional/framework/qemu.go:1270
**Reviewer:** reviewer-go

`regexpMatch` function defined in production file but only used by tests. Unnecessary production surface area for test-only indirection. Замечание.

**N12. String concatenation inside WriteString**
**File:** tests/functional/main/forward_test.go:26-27
**Reviewer:** reviewer-go

String concatenation inside `WriteString` creates intermediate strings, defeating the purpose of `strings.Builder`. Minor inefficiency in test helper, not a hot path. Замечание.

**N13. Magic number 20 (IPv4 header size) without comment**
**File:** modules/decap/tests/functional/decap_test.go:880-884
**Reviewer:** reviewer-go

Magic number 20 (IPv4 header size) in byte calculation formula without comment or named constant. Formula breaks silently if header size changes or IPv6 variant is added. Замечание.

**N14. require.Error checks timeout, not specifically recirc drop**
**File:** tests/functional/main/forward_test.go:347-349
**Reviewer:** reviewer-go

`require.Error` on `SendPacketAndParse` checks timeout, not specifically recirc drop. Test could pass for wrong reason (any timeout), but counter assertions compensate. Замечание.

**N15. clear() builtin requires Go 1.21+**
**File:** common/go/dataplane/packet_test.go:65-69
**Reviewer:** reviewer-go

Uses `clear()` builtin requiring Go 1.21+ (project requires 1.24.13+, so safe). None — correct usage given project Go version requirement. Замечание.

**N16. New BaselineTag invalidates cached VM baseline**
**File:** tests/functional/main/framework_test.go:107-110
**Reviewer:** reviewer-go

New `BaselineTag` invalidates cached VM baseline, may cause CI delays on first run. First CI run after merge recreates baseline snapshot. Замечание.

**N17. Magic number 6 for expected mirror drop count**
**File:** modules/mirror/tests/functional/mirror_test.go:690
**Reviewer:** reviewer-go

Magic number 6 for expected drop count without explanation of the mirror clone partitioning math. Future developers cannot verify the expected count without reverse-engineering the C implementation. Замечание.

---

## Changed Files (21 total)

lib/dataplane/packet/packet.h, lib/dataplane/worker/worker.c, lib/dataplane/worker/worker.h, lib/dataplane/worker/pipeline_round.c, lib/controlplane/config/econtext.h, lib/controlplane/config/econtext.c, lib/controlplane/config/zone.h, lib/controlplane/config/zone.c, dataplane/config.c, dataplane/config.h, dataplane/bootstrap.c, dataplane/dataplane.c, lib/dataplane/config/plugin_abi_assert.h, lib/utils/packet.c, lib/utils/test.c, lib/dataplane_ut/dataplane_ut.c, modules/mirror/dataplane/dataplane.c, modules/unrdup/dataplane/dataplane.c, lib/tests/dataplane/worker_clone_test.c, lib/filter/tests/helpers.h, dataplane.yaml

## Struct Size Changes

| Struct | Before | After |
|--------|--------|-------|
| packet | 48 | 56 |
| module_ectx | 184 | 192 |
| device_entry_ectx | new | 216 |
| dp_config | 1184 | 1184 (unchanged, padding) |

## Test Coverage

Unit + functional tests: recirc init, budget, clone, zeroing, mbuf geometry, forward/mirror/route/decap. All passing.

---

## Verdict: CHANGES REQUESTED

The C dataplane implementation and architecture are correct and well-tested. However, 3 blocking issues in the Go/test layer must be resolved:

1. **B1:** Restore pgrep error diagnostics in `realPgrepRunner` (at minimum, log non-exit-1 errors via `Warnf`)
2. **B2:** Rename `Test_`-prefixed tests in `decap_test.go` to follow `Test<Subject>_<Case>` convention
3. **B3:** Add doc comment and fix naming for `TestNewHarnessRejectsInvalidPacketRecircLimit` in `dataplane_ut_test.go`

The 17 non-blocking notes are recommendations for future cleanup, not merge blockers.
