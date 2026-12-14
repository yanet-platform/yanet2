# Управление L3B v2

Запустите обе службы на одной версии общей памяти. Затем создайте группу Service, виртуальный сервис и конфигурацию модуля.
Перед созданием каждого объекта запросите разрешение для его типа и имени. Сохраните `planned_incarnation` и передайте только `permit` в параметре `--permit`.

```sh
yanet-cli-l3b v2 prepare-create service dns
yanet-cli-l3b v2 service create --name dns --permit "$SERVICE_PERMIT"
yanet-cli-l3b v2 service get --name dns
yanet-cli-l3b v2 prepare-create virtual-service dns-udp
yanet-cli-l3b v2 vs create --name dns-udp --file vs.yaml --permit "$VS_PERMIT"
yanet-cli-l3b v2 vs status --name dns-udp
```

Если ответ на создание потерян, проверьте исход по сохранённому идентификатору. Используйте тот же тип и имя.

```sh
yanet-cli-l3b v2 prepare-create service dns --resolve-incarnation "$PLANNED_ID"
```

Команда отменяет неиспользованное разрешение этой попытки. Поле `current_incarnation` содержит текущий идентификатор или `absent`. Только совпадение с `planned_incarnation` подтверждает ваш экземпляр. После потери ответа на проверку повторите проверку.

В файле `vs.yaml` укажите идентификатор экземпляра группы из ответа `service get`. Замените значение `PARENT_ID` на этот идентификатор в формате Base64.

```yaml
parent: {name: dns, incarnation: PARENT_ID}
key: {vip: 192.0.2.53, protocol: udp, port: 53}
scheduler: wrr
source_base_ipv4: 198.51.100.1
max_session_slots: 131072
session_timeouts: {udp: 30000}
reals:
  - destination: 203.0.113.1
    initial_weight: 1
```

Поле `session_timeouts` задаёт сроки в миллисекундах. Для UDP служба выбирает 60000 мс, если вы пропустили значение. Явный ноль отключает сохранение живой привязки.

В файле конфигурации модуля укажите список `bindings`. Для каждого элемента задайте имя и идентификатор экземпляра виртуального сервиса.

```sh
yanet-cli-l3b v2 prepare-create module-config edge
yanet-cli-l3b v2 module-config create --name edge --file module.yaml --permit "$MODULE_PERMIT"
yanet-cli-l3b v2 module-config status --name edge
```

Для изменения объекта используйте последний токен. Если служба вернула `Aborted`, прочитайте объект заново. Для допуска сервера включите его через `vs set-real-state`. Служба также требует успешных результатов всех обязательных проверок.
