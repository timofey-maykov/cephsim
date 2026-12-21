# cephsim

Перед работами на Ceph обычно нужно понять, можно ли выключить хост, сколько данных поедет и хватит ли места на остальных OSD. cephsim считает это на копии карты кластера. Для расчёта хватает снимка. Доступ к Ceph нужен только на время сбора.

## Попробовать на тестовом кластере

В репозитории есть [синтетический снимок](testdata/snap-synthetic). В нём 3 стойки, 12 хостов, 144 OSD и один пул `rbd` с тремя копиями. Для сборки нужен Go 1.22 или новее.

```bash
go build -o cephsim .
./cephsim simulate -snap testdata/snap-synthetic -action failure -target rack1
./cephsim simulate -snap testdata/snap-synthetic -action rebalance -backfills 1 -compare
```

В первом случае смотрим, сколько PG останется без запаса при потере стойки. Во втором прикидываем время балансировки при разных значениях `osd_max_backfills`. На тестовом снимке нет истории recovery, поэтому скорость берётся из настроек по умолчанию.

## Посчитать на своём кластере

Снимки и отчёты лучше хранить за пределами репозитория. В них есть имена хостов, пулы, топология и адрес источника метрик.

```bash
WORK="$HOME/cephsim-data"
SNAP="$WORK/snap-demo"
mkdir -p "$WORK"
./cephsim collect -o "$SNAP" -name demo -ceph "sudo ceph"
./cephsim verify -snap "$SNAP"
```

Для `verify` нужен `osdmaptool` или Docker. Если запускаете cephsim с ноутбука, [снимок можно собрать по SSH](docs/commands.md#снимок-без-cephsim-на-кластере).

Для оценки времени лучше взять скорость из истории recovery. В `PROM_URL` укажите адрес Prometheus или VictoriaMetrics, в `-selector` подставьте метку своего кластера.

```bash
./cephsim calibrate -snap "$SNAP" -prometheus "$PROM_URL" \
  -selector 'cluster="demo"' -since 30d

./cephsim simulate -snap "$SNAP" -action maintenance -target host-07 -noout -window 3h
./cephsim simulate -snap "$SNAP" -action rebalance -backfills 1 -format html > "$WORK/rebalance.html"
./cephsim report -snap "$SNAP" > "$WORK/cluster.html"
```

`simulate` считает один сценарий. `report` по очереди проверяет отказ и обслуживание каждого хоста, стойки и ряда. Оба отчёта открываются в браузере без доступа к кластеру.

## Сценарии

| Задача | `-action` |
|---|---|
| Выключить хост на время работ | [maintenance](docs/scenarios.md#maintenance) |
| Проверить отказ OSD, хоста или стойки | [failure](docs/scenarios.md#failure) |
| Вывести OSD или хост из кластера | [drain](docs/scenarios.md#drain) |
| Выровнять заполнение OSD и уточнить ETA после старта | [rebalance](docs/rebalance.md) |
| Добавить хосты | [expand](docs/scenarios.md#expand) |
| Сменить CRUSH-правило пула | [rule](docs/scenarios.md#rule) |
| Изменить число PG | [pgnum](docs/scenarios.md#pgnum) |
| Разбить хосты на группы для обслуживания | [rolling](docs/scenarios.md#rolling) |

## Что проверить перед работами

Если идёт recovery, смотрите на текущий `acting`. Флаг `-assume-clean` показывает, что будет после восстановления. Решать по этому расчёту, можно ли выключать хост прямо сейчас, рискованно.

Время backfill зависит от нагрузки, размера объектов и того, какие PG поедут. Если в mgr уже есть план, [передайте его в расчёт](docs/rebalance.md#если-план-уже-создан) через `-balancer-plan`. Для EC пока есть только проверки на синтетике.

[Команды и флаги](docs/commands.md) · [Калибровка](docs/calibration.md) · [Расчёт](docs/model.md) · [Проверки и ограничения](docs/accuracy.md) · [Разработка](docs/development.md)

[Лицензия MIT](LICENSE)
