# Команды

```
cephsim collect   -o DIR                       снять снимок кластера
cephsim verify    -snap DIR                    сверить раскладку с osdmaptool и pg ls
cephsim calibrate -snap DIR -prometheus URL    скорость recovery и клиентская нагрузка по истории
cephsim simulate  -snap DIR -action A [флаги]  посчитать сценарий
cephsim eta       -plan FILE -start TIME ...  уточнить ETA по метрикам
cephsim report    -snap DIR > cluster.html     карта рисков всего кластера
```

Соберите бинарник командой `go build -o cephsim .` и добавьте его в `PATH` или запускайте как `./cephsim`. Для `verify` нужен локальный `osdmaptool` или Docker.

## collect

`collect` сохраняет состояние кластера в каталог из `-o`. Запускайте там, где есть доступ к Ceph CLI. Для нового снимка заведите отдельный каталог, чтобы не подхватить старую калибровку.

| Флаг | По умолчанию | Что |
|------|--------------|-----|
| `-o DIR` | - | каталог снимка, создаётся |
| `-ceph CMD` | `ceph` | как вызывать ceph: `"sudo ceph"`, `"cephadm shell -- ceph"` |
| `-name NAME` | - | имя кластера для отчёта |

В кластере `collect` выполняет только команды чтения.

| Файл | Команда | Зачем |
|------|---------|-------|
| `osdmap.bin` | `ceph osd getmap` | бинарная osdmap для `verify` (через stdout, работает и в `cephadm shell`) |
| `osd_dump.json` | `ceph osd dump -f json` | пулы, OSD up/in/reweight, `pg_upmap`, `pg_upmap_items`, ratio |
| `osd_tree.json` | `ceph osd tree -f json` | дерево хост/стойка/ряд для имён в `-target` и отчёта |
| `crush.json` | `ceph osd crush dump -f json` | CRUSH-карта: бакеты, веса, правила, tunables, choose_args |
| `osd_df.json` | `ceph osd df -f json` | размер и занятость каждого OSD, класс |
| `pg_ls.json` | `ceph pg ls -f json` | up и acting каждой PG, байты и объекты |
| `status.json` | `ceph status -f json` | текущая скорость записи (`write_bytes_sec`) для догона после noout |
| `ec_profiles.json` | `ceph osd erasure-code-profile get <p>` | параметры EC-пулов. Если их нет, файл содержит `{}` |
| `meta.json` | `ceph config show osd.N ...`, `ceph config get mon mon_max_pg_per_osd` | время снимка, `osd_max_backfills`, mClock, `mon_max_pg_per_osd` |

Для оценки mClock берём профиль планировщика, IOPS и пропускную способность по одному OSD на тип диска. Если параметры на хостах разные, проверьте значения в `meta.json`.

### Снимок без cephsim на кластере

Передайте SSH в `-ceph`. Бинарник останется на вашей машине, туда же запишется снимок.

```bash
SNAP="$HOME/cephsim-data/snap-demo"
cephsim collect -o "$SNAP" -name demo -ceph "ssh -T admin@mon.example.org sudo -n ceph"
```

Каждая команда открывает отдельное подключение. Нужен вход без запроса пароля. Проверьте, что при входе в stdout не попадает приветствие, иначе оно окажется в JSON и бинарной карте.

## verify

Сверяет Go-раскладку со штатными инструментами Ceph. Делайте один раз на каждый новый кластер и после обновления Ceph. Если сверка не сошлась, simulate на этом кластере неточен.

| Флаг | По умолчанию | Что |
|------|--------------|-----|
| `-snap DIR` | - | снимок |
| `-image` | `quay.io/ceph/ceph:v20` | образ для `osdmaptool` через docker |
| `-ceph-bin DIR` | - | каталог с локальными `osdmaptool` и `crushtool` |
| `-out-osd N` | первый существующий | OSD для проверки out |

Сначала `verify` сравнивает раскладку с `osdmaptool --test-map-pgs-dump-all`, потом повторяет проверку с `--mark-out N`. Для снимка из `collect` дополнительно сверяет `up` каждой PG с `pg_ls.json`.

Если во время сбора менялась карта, повторите `collect`. Про разницу между `up` и `acting` подробнее в [проверках](accuracy.md#как-проверить-свой-снимок).

## calibrate

`calibrate` берёт из Prometheus или VictoriaMetrics скорость на активную PG, число объектов в секунду и клиентскую нагрузку. Результат пишет в `calibration.json` рядом со снимком. При следующем запуске `simulate` и `report` прочитают файл сами.

| Флаг | По умолчанию | Что |
|------|--------------|-----|
| `-snap DIR` | - | снимок, куда писать `calibration.json` |
| `-prometheus URL` | - | API Prometheus; для кластерной VictoriaMetrics укажите URL с путём `/select/0/prometheus` |
| `-selector` | - | метки одного кластера, например `'cluster="demo"'` |
| `-since` | `30d` | глубина истории (`30d`, `72h`) |
| `-omap-since` | как `-since` | [история OMAP](calibration.md#omap) по пулам. Для длинного периода сохраняется исходный шаг |
| `-step` | `5m` | шаг выборки и окно `rate()`; растёт сам, если точек больше 10 000 |
| `-source` | `pool` | `pool` и `auto` считают скорость на активную PG, `osd` включает прежний расчёт по OSD |
| `-metric` | `ceph_osd_recovery_bytes` | только для `-source osd`, счётчик байт recovery на OSD |
| `-backfills` | `1` | только для `-source osd`, значение `osd_max_backfills` за период |
| `-percentile` | `75` | перцентиль скорости на активную PG или на занятый OSD при `-source osd` |
| `-min-mbps` | `1` | ниже - OSD или пул не считается занятым recovery |

Переменная `CEPHSIM_PROM_TOKEN` - bearer-токен, если API требует авторизации.

```bash
cephsim calibrate -snap "$SNAP" -prometheus "$PROM_URL" -selector 'cluster="demo"' -since 30d
```

Посмотрите, сколько замеров нашлось для каждого класса. Если за месяц backfill прошёл один раз за пару минут, лучше взять период побольше. [Как проверить калибровку](calibration.md).

## eta

```bash
cephsim eta -plan "$WORK/plan.json" -start "$START" \
  -prometheus "$PROM_URL" -selector 'cluster="demo"' -window 30m
```

| Флаг | Что передать |
|---|---|
| `-plan` | JSON из `simulate -action rebalance -format json` с данными, объектами или ключами OMAP для переноса |
| `-start` | время начала работ в RFC3339 с часовым поясом |
| `-prometheus` | тот же адрес API, что и в `calibrate` |
| `-selector` | метки одного кластера без фигурных скобок |
| `-window` | окно для средней скорости, по умолчанию `30m`. Шаг в одну минуту |
| `-format` | `text` по умолчанию или `json` |

В JSON `as_of` показывает конец последней полной минуты, `window_seconds` задаёт длину окна. В `progress` у каждого пула отдельная строка для данных (`bytes`), объектов (`objects`) и ключей (`omap_keys`). Для старых планов без разбивки по пулам команда считает общий прогресс и выводит предупреждение.

| Поля | Значение |
|---|---|
| `planned`, `observed`, `remaining` | План, оценка с начала работ и остаток |
| `per_second`, `remaining_seconds` | Средняя скорость за окно и сколько секунд осталось при такой скорости |
| `limiting_pool_id`, `limiting_metric` | Пул и метрика, которые определяют срок или мешают его посчитать |
| `estimated_finish` | Когда закончится весь перенос |
| `partial_estimated_finish` | Срок по активным метрикам, если по другим есть остаток, а скорость нулевая |

Суммарные `planned_bytes`, `recovery_bytes`, `remaining_bytes` и `bytes_per_second` относятся к данным объектов без OMAP. Если все плановые значения достигнуты или по какому-то остатку нет движения, `estimated_finish` в ответе не будет. Причина указана в `status`.

Запрос охватывает от 1 до 10 000 полных минут с начала работ. При пропуске данных хотя бы по одному пулу из плана команда вернёт ошибку. [Пример от сбора снимка до пересчёта ETA](rebalance.md).

## report

Проверяет по очереди хосты, стойки и ряды. Если нужно понять, какие хосты можно выключить сегодня, начните с колонки «сейчас».

```bash
cephsim report -snap "$SNAP" > cluster.html
cephsim report -snap "$SNAP" -window 1h -format json > cluster.json
```

| Флаг | По умолчанию | Что |
|------|--------------|-----|
| `-snap DIR` | - | снимок |
| `-window` | `2h` | окно обслуживания одного хоста или партии |
| `-gap` | `15m` | пауза между партиями в расписании |
| `-backfills` | из `meta.json`, иначе 2 | `osd_max_backfills` |
| `-client-load` | `p95` | клиентская нагрузка из калибровки |
| `-max-pg-per-osd` | из `meta.json`, иначе 250 | `mon_max_pg_per_osd` |
| `-format` | `html` | `html` или `json` |

Для каждого бакета от хоста до ряда, кроме корня, есть три расчёта.

| Проверка | Как | Что показывает |
|----------|-----|----------------|
| обслуживание с noout | maintenance, только доступность | сколько PG станут недоступны и сколько останутся без запаса |
| внезапный отказ | failure с полной перебалансировкой | недоступные PG, заполненность после, переполнение, переезд и время |
| сейчас | maintenance по acting из `pg ls` | сколько PG станут недоступны, если выключить прямо сейчас, пока идёт recovery |

Первые две проверки используют `up`. Для колонки «сейчас» берём `acting`. Если сейчас хост выключить нельзя, а по `up` всё в порядке, проверьте, на каких PG ещё идёт восстановление.

В отчёте также есть расписание обслуживания, запас места до nearfull и список самых больших пулов. Запас считается при условии, что занятое место на OSD растёт пропорционально текущему заполнению.

| Риск | Когда |
|------|-------|
| отказ одного домена делает данные недоступными | при отказе хоста, стойки или ряда есть inactive или incomplete PG |
| потеря домена переполнит кластер | после переезда OSD выше backfillfull или full; если тип домена не ниже `mon_osd_down_out_subtree_limit`, Ceph сам OSD не выведет - тогда это предупреждение «не выводить вручную» |
| домен нельзя выключить даже на обслуживание | недоступные PG при noout в здоровом кластере |
| идёт восстановление | в снимке есть PG без полного числа копий; называются хосты, которые можно выключать прямо сейчас |
| OSD выше nearfull; backfillfull не ниже full | по порогам из osdmap |
| пулы с `min_size 1` | у replicated-пулов |
| флаги `noout`, `norebalance`, `nobackfill`, `norecover`, `noscrub`, `nodeep-scrub`, `pause` | по `flags` в osdmap снимка |
| кластер не в HEALTH_OK | проверки из `ceph status` с расшифровкой частых кодов |
| слишком много PG на OSD | максимум выше `mon_max_pg_per_osd` |

## simulate

```
cephsim simulate -snap DIR -action ACTION [флаги]
```

### Общие флаги

| Флаг | По умолчанию | Что |
|------|--------------|-----|
| `-snap DIR` | - | снимок |
| `-action` | `maintenance` | `maintenance`, `failure`, `drain`, `rebalance`, `expand`, `rule`, `pgnum`, `rolling` |
| `-target` | - | имена из `ceph osd tree` через запятую: `host-07`, `rack2`, `row2`, `osd.12`. Обязателен для maintenance, failure, drain |
| `-backfills N` | из `meta.json`, иначе 2 | `osd_max_backfills` во время работ |
| `-slot-mbps` | калибровка, иначе `hdd=40,ssd=150,nvme=300` | скорость одного слота по классам, MB/s |
| `-slot-ops` | калибровка, иначе без предела | объектов/с на слот по классам |
| `-client-load` | `p95` | клиентская нагрузка из калибровки: `p50`, `p95`, `p99`, `recovery` (среднее во время прошлых recovery), `none` |
| `-client-ops`, `-client-mbps` | - | нагрузка на один OSD вручную, для всех классов; отменяет `-client-load` |
| `-assume-clean` | выкл. | доступность по up-наборам, то есть как после завершения текущего recovery или backfill |
| `-max-pg-per-osd` | из `meta.json`, иначе 250 | `mon_max_pg_per_osd` |
| `-compare` | выкл. | для rebalance сравнить 1, 2 и 3 backfills. [Остальные варианты](model.md#сравнение-вариантов) |
| `-format` | `text` | `text`, `json` или `html` |
| `-no-color` | выкл. | без ANSI-цветов (в пайпе цвет выключается сам) |

Приоритет скоростей: значения по умолчанию, поверх них `calibration.json`, поверх него флаги. Если задан `-slot-mbps`, отметка о калибровке в отчёте снимается.

### Флаги сценариев

| Флаг | Сценарий | Что |
|------|----------|-----|
| `-noout` | maintenance | данные не переносятся, пока хост выключен |
| `-window` | maintenance, rolling | длительность работ (на партию в rolling), по умолчанию `3h` |
| `-add SPEC` | expand | новый хост; флаг повторяется. Формат - в [scenarios.md](scenarios.md#expand) |
| `-pool` | rule, pgnum, rebalance | имя или ID пула. Для rebalance можно не указывать |
| `-balancer-plan FILE` | rebalance | [готовый план upmap](rebalance.md#если-план-уже-создан) из `ceph balancer dump` |
| `-gap-pp` | rebalance | минимальная разница заполнения в процентных пунктах, по умолчанию 5 |
| `-rule` | rule | существующее CRUSH-правило |
| `-new-rule SPEC` | rule | новое правило. Формат - в [scenarios.md](scenarios.md#rule) |
| `-pg-num N` | pgnum | новый `pg_num`; `pgp_num` станет таким же |
| `-parallel N` | rolling | не больше N хостов в партии; 0 - сколько позволяет доступность |
| `-gap` | rolling | пауза между партиями, по умолчанию `15m` |

### HTML-отчёт

Весь отчёт помещается в один HTML-файл. Для просмотра достаточно браузера.

```bash
cephsim simulate -snap "$SNAP" -action drain -target host-07 -compare -format html > drain-host-07.html
cephsim simulate -snap "$SNAP" -action rolling -window 2h -assume-clean -format html > rolling.html
```

В разделе OSD откройте таблицу под графиком. Поиск работает по имени хоста и номеру OSD. Фильтр «Только с переносами» оставляет диски, которые будут принимать или отдавать данные.

График показывает, сколько данных ещё осталось перенести. Модель считает скорость каждого OSD постоянной. На практике к концу работ могут остаться несколько PG на одном медленном диске.

Для `rolling` в отчёте есть расписание по группам и список хостов, которые нельзя выключить даже по одному.

### JSON-вывод

`-format json` выдаёт ту же информацию, что текстовый отчёт. Длительности (`recovery_time`, `catchup_time`, `window`, `time`, `start`, `gap`, `total_time`) - в **наносекундах** (Go `time.Duration`). Значение 0,8 соответствует заполнению на 80%. Прогноз выше 1 означает, что данные не поместятся.

Сценарии кроме rolling:

| Поле | Что |
|------|-----|
| `rebalance` | `fill_before` и `fill_after` содержат минимум и максимум заполнения. В `pool_ids` только пулы с переносами |
| `rebalance.omap_by_pool` | скорости обработки ключей для пулов из плана и число замеров |
| `rebalance.moves[]` | переносы из плана. Для каждого указаны `pgid`, `from`, `to`, `bytes`, `objects`, `omap_bytes`, `omap_keys`. В `moved_bytes` учтены данные и OMAP |
| `scenario` | входные параметры, включая скорости и нагрузку, с которыми считалось |
| `verdict` | `ok`, `warn`, `bad` |
| `reasons[]` | `{level, text}` - почему такой вердикт |
| `plan[]` | команды и шаги |
| `pg_degraded`, `pg_inactive`, `pg_incomplete`, `pg_at_risk` | доступность |
| `pg_undersized_now` | PG, у которых acting неполный уже в снимке |
| `pg_lost_already_undersized` | из inactive/incomplete - те, что были неполными ещё до сценария |
| `moved_bytes`, `moved_objects`, `moved_pgs` | переезд (байты и объекты считаются по каждой новой копии) |
| `recovery_time`, `recovery_stalled` | время до конца переезда; stalled - упрётся в backfillfull |
| `bottleneck` | OSD, определяющий время: `in_bytes`, `out_bytes`, `in_objects`, `out_objects`, `limit` (`bytes`, `objects`, `omap`, `mclock`) |
| `catchup_bytes`, `catchup_time` | догон записей после maintenance с noout |
| `max_osd_before`, `max_osd_after`, `top_osds[]` | заполненность OSD до и после |
| `nearfull_before`, `nearfull_after`, `backfillfull_after`, `full_after` | сколько OSD выше порогов |
| `ratios_near_backfill_full` | пороги кластера |
| `pg_per_osd` | `before_avg`, `before_max`, `after_avg`, `after_max`, `after_max_osd` |
| `pg_undersized_forever`, `pg_upmap_stuck` | PG без полного набора после переезда; PG, чьи upmap всё ещё указывают на выводимые OSD |
| `added_osds`, `added_fill_min_max`, `change` | expand, rule, pgnum: новые OSD, их заполненность после, описание изменения |
| `class_moves` | класс → `[байт, объектов]`, принятых OSD этого класса |
| `clients` | класс → доли ёмкости mClock: `demand_share`, `client_cap_share`, `recovery_share`, `clients_throttled` |
| `pools[]` | по пулам: PG, degraded, inactive, без запаса, remapped, undersized |
| `variants[]` | при `-compare`: `name`, `noout`, `backfills`, `moved_bytes`, `time`, `verdict`, `best` |

rolling:

| Поле | Что |
|------|-----|
| `batches[]` | `hosts`, `osds`, `pg_degraded`, `pg_at_risk`, `catchup_bytes`, `catchup_time`, `start`, `time` |
| `blocked[]` | хосты, которые нельзя выключить даже поодиночке: `pg_inactive`, `pg_incomplete`, `pg_already_undersized` |
| `total_time`, `max_parallel`, `gap`, `pg_undersized_now` | итог и параметры |
| `verdict`, `reasons`, `plan` | как выше |
