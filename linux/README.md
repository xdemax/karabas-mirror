# Karabas Go update mirror

Небольшой локальный сервер обновлений ядер и прошивки для **Karabas Go / Mini / Mini G**.
Синхронизирует официальное зеркало `dl.karabas.uk` (с fallback на `karabas.uk`) в локальный
каталог и отдаёт файлы по тем же путям и правилам, которые уже понимает меню:

```
GET /dl/cores/index.txt
GET /dl/cores/<file>.kg?v=<первые 8 hex sha256>
GET /dl/cores/<file>.kgfw?v=<первые 8 hex sha256>
```

Сервер не требует базы данных и зависимостей — только Python 3.8+ и стандартная библиотека.
Индекс копируется **байт в байт**, поэтому маски плат, build и sha256 остаются ровно такими,
какими их публикует официальный сервер.

## Быстрый старт

```bash
# один раз скачать индекс и все ядра/прошивки (~170 МБ)
python3 mirror.py sync --data-dir ./data

# запустить сервер; sync сразу при старте и потом раз в 10 минут
python3 mirror.py serve --data-dir ./data --bind 0.0.0.0 --port 8095 --sync-every 600
```

Проверка:

```bash
curl -s http://127.0.0.1:8095/healthz
curl -s http://127.0.0.1:8095/dl/cores/index.txt | head
curl -sI http://127.0.0.1:8095/dl/cores/musicplayer.kg
```

Первый `sync` качает около **170 МБ** (71 ядро + 3 образа прошивки). Дальше скачиваются только
изменившиеся файлы.

## Что лежит в хранилище

```
data/
  index.txt              # копия upstream index.txt (format 4)
  state.json             # последний sync: время, sha индекса, сколько скачано
  manifest.json          # кэш mtime+sha проверенных файлов (для sync раз в 10 минут)
  *.kg                   # ядра
  karabas_*.kgfw         # образы прошивки RP2040
  *.part                 # недокачанный файл (не отдаётся)
  .sync.lock             # защита от двух одновременных sync
  visitors.json          # счётчик уникальных посетителей (хеши, без адресов)
```

`*.part` и `*.tmp` никогда не отдаются: сервер разрешает только `*.kg` и `*.kgfw` с безопасным
именем.

## HTTP-контракт

| Что | Как |
|---|---|
| Индекс | `GET /dl/cores/index.txt`, `Content-Type: text/plain` |
| Файл | `GET /dl/cores/<name>`, `Content-Type: application/octet-stream` |
| Query | `?v=<sha8>` принимается и игнорируется (как у origin upstream) |
| Докачка | `Range: bytes=N-` → `206 Partial Content` + `Content-Range` |
| Размер | всегда `Content-Length` |
| `HEAD` | поддержан |
| Кэш | файлы `Cache-Control: public, max-age=14400`; индекс `no-cache` |
| Ошибки | `404` — нет файла, `416` — плохой Range, `503` — ещё не было sync |

Индекс и файлы отдаются с `Accept-Ranges: bytes`. TLS не нужен и не поддерживается: ESP8266
в меню умеет только обычный HTTP.

## Как работает sync

1. Скачивает `index.txt` с первого доступного upstream:
   - `http://dl.karabas.uk/dl/cores/`
   - `http://karabas.uk/dl/cores/`
2. Проверяет, что это действительно индекс Karabas (`# karabas.uk core mirror`) и что все
   строки корректны.
3. Для каждого уникального файла из `core`/`fwimage`:
   - если файл уже есть и его размер/sha256 совпадают с индексом — пропускает;
   - повторно хеширует только файлы, у которых изменился размер или mtime (кэш
     `manifest.json`), поэтому sync раз в 10 минут не перечитывает 170 МБ;
   - иначе качает `<file>.kg?v=<sha8>` (тот же URL, что у меню: CDN кэширует `.kg` по
     query string, без `?v=` можно получить старую версию);
   - пишет в `<name>.part`, при обрыве продолжает с `Range`;
   - проверяет размер и sha256, затем атомарно заменяет файл.
4. Только после успешной проверки **всех** файлов атомарно заменяет `index.txt`.
   Если хоть один файл не скачался/не сошёлся по хешу, старый индекс остаётся рабочим.
5. Пишет `manifest.json` (кэш проверенных файлов) и `state.json` для `/healthz`.

Особенности:

- Один sync за раз: `flock` на `.sync.lock`. Второй процесс (например, cron и сервер) получит
  ошибку «another sync is already running».
- `--verify` заставляет перехешировать все локальные файлы, игнорируя `manifest.json`
  (например, после ручного восстановления каталога из бэкапа).
- Старые версии файлов не удаляются автоматически. Это даёт возможность доскачать файл по
  старому индексу; чистить каталог можно вручную или отдельным cron.
- Если upstream убрал ядро из индекса, локальный файл остаётся, но в новом индексе его нет.
- Гонка «клиент взял старый индекс, а файл уже заменился» возможна, как и у любого origin.
  Меню проверяет sha256 и в этом случае прерывает установку, не оставляя полуфайла.

## Настройка меню

В `karabas-go-core-menu/src/sw/update.h`:

```c
#define UPD_HOST        "192.168.1.10"   // или имя локального зеркала
#define UPD_HOST_DIRECT "192.168.1.10"   // fallback: тоже локальный, чтобы не уходить в интернет
#define UPD_PATH        "/dl/cores/"
```

Порт по умолчанию в `src/sw/http.c` — **80**:

```c
#ifndef HTTP_PORT
#define HTTP_PORT 80
#endif
```

Сервер зеркала по умолчанию слушает **8095**, поэтому меню нужно собрать с
`-DHTTP_PORT=8095` (в `CFLAGS` сборки `src/sw`). Альтернатива — reverse proxy на 80-й порт,
но это не обязательно. Адрес и порт вносятся в меню отдельным изменением, как и планировалось.

`Host:` в HTTP-запросе меню и `AT+CIPSTART` используют `UPD_HOST`; DNS-имя должно разрешаться
ESP8266, поэтому проще всего указать IP или имя, которое резолвит локальный DNS.

## systemd

```bash
sudo useradd --system --home /var/lib/karabas-mirror --shell /usr/sbin/nologin karabas
sudo mkdir -p /opt/karabas-mirror /var/lib/karabas-mirror
sudo cp mirror.py /opt/karabas-mirror/
sudo chown -R karabas:karabas /var/lib/karabas-mirror
sudo cp karabas-mirror.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now karabas-mirror
```

Юнит слушает порт из `KARABAS_MIRROR_PORT` (по умолчанию **8095**). Порт хранится в
`/etc/default/karabas-mirror`:

```ini
KARABAS_MIRROR_PORT=8095
```

Порт больше 1024, поэтому `CAP_NET_BIND_SERVICE` и root не нужны.

Логи:

```bash
journalctl -u karabas-mirror -f
```

## Debian

Сервис не зависит от дистрибутива: нужен только `python3` и systemd. Проверено на Debian 12/13;
на Debian 11 тоже работает (Python 3.9).

### Перенос целиком

На машине-источнике:

```bash
tar czf karabas-mirror-linux.tar.gz -C /home/demo/Загрузки/karabas_go/"update server" linux
scp karabas-mirror-linux.tar.gz user@debian:/tmp/
```

На Debian:

```bash
sudo apt-get update
sudo apt-get install -y python3
cd /tmp
tar xzf karabas-mirror.tar.gz
cd karabas-mirror
sudo ./install-debian.sh
```

Скрипт:

- создаёт системного пользователя `karabas`, если его нет;
- ставит `mirror.py` в `/opt/karabas-mirror`;
- создаёт `/var/lib/karabas-mirror` (данные принадлежат `karabas`);
- ставит и запускает `karabas-mirror.service` (порт 8095 из `/etc/default/karabas-mirror`);
- **не трогает** уже существующий `data/`, поэтому скрипт можно запускать повторно.

Проверка:

```bash
curl -s http://127.0.0.1:8095/healthz
curl -sI http://127.0.0.1:8095/dl/cores/index.txt
curl -sI http://127.0.0.1:8095/dl/cores/boot.kg
```

Первый sync (~170 МБ) идёт в фоне; до его завершения `index.txt` отдаёт `503`, это нормально.

### Порт и параметры sync

Порт хранится в `/etc/default/karabas-mirror`, unit читает его при старте:

```ini
KARABAS_MIRROR_PORT=8095
```

Если нужен другой порт — поменяйте значение и перезапустите:

```bash
sudo systemctl restart karabas-mirror
```

Правка `/etc/systemd/system/karabas-mirror.service` не нужна. Меню собирается с
`-DHTTP_PORT=8095` (или с тем портом, который выбран).

Там же можно задать источник и терпение к медленному каналу:

```ini
# только direct-хост (например, если под VPN только karabas.uk):
KARABAS_MIRROR_UPSTREAM=http://karabas.uk/dl/cores/
# таймаут одного чтения и число попыток на файл:
KARABAS_MIRROR_TIMEOUT=120
KARABAS_MIRROR_RETRIES=5
```

Без `KARABAS_MIRROR_UPSTREAM` сервер сначала идёт на `dl.karabas.uk`, ждёт таймаут и только
потом пробует `karabas.uk`. Если VPN есть только для второго — укажите его явно, иначе каждый
файл будет терять 30 секунд на первом хосте.

### Перекачать заново

Обычный перезапуск **не** начинает с нуля: недокачанные `.part` продолжаются с места обрыва.

Перекачать все файлы заново, не удаляя старые до успешной проверки:

```bash
sudo systemctl stop karabas-mirror
sudo -u karabas python3 /opt/karabas-mirror/mirror.py sync \
  --data-dir /var/lib/karabas-mirror --force
sudo systemctl start karabas-mirror
```

`--force` игнорирует уже готовые файлы и скачивает всё заново. Чтобы заодно выбросить
недокачанные куски:

```bash
sudo rm -f /var/lib/karabas-mirror/*.part
```

Полный сброс (индекс, manifest и все файлы) — только если действительно нужно:

```bash
sudo systemctl stop karabas-mirror
sudo find /var/lib/karabas-mirror -maxdepth 1 -type f -delete
sudo systemctl start karabas-mirror
```

### Перенос уже скачанных данных

Чтобы не качать 170 МБ заново:

```bash
sudo systemctl stop karabas-mirror          # на Debian
rsync -a /старый/путь/data/ user@debian:/tmp/karabas-data/
# на Debian:
sudo rsync -a /tmp/karabas-data/ /var/lib/karabas-mirror/
sudo chown -R karabas:karabas /var/lib/karabas-mirror
sudo systemctl start karabas-mirror
```

`rsync -a` сохраняет mtime, поэтому `manifest.json` остаётся валидным и первый sync после
переноса не будет перехешировать всё. Если mtime не сохранились — не страшно: первый sync
перехеширует файлы и обновит manifest.

### Firewall

Если включён ufw:

```bash
sudo ufw allow 8095/tcp
```

Если ufw нет, откройте порт средствами nftables/iptables или проверьте, что он не закрыт
провайдером/облаком.

### Обновление кода

```bash
sudo install -m 0755 mirror.py /opt/karabas-mirror/mirror.py
sudo systemctl restart karabas-mirror
```

Данные и `manifest.json` при этом не трогаются.

## Docker

```bash
docker build -t karabas-mirror .
docker run -d --name karabas-mirror \
  -p 8095:8095 \
  -v karabas-mirror-data:/data \
  --restart unless-stopped \
  karabas-mirror
```

В контейнере сервер слушает 8095; наружу публикуется тем же портом. Если нужен 80-й,
используйте `-p 80:8095`.

## Проверка и тесты

```bash
python3 -m unittest -q
```

Тесты поднимают фейковый upstream и проверяют: sync, повторный sync без скачивания, неверный
sha256 (индекс не публикуется), отдачу индекса/файла, `Range`/`206`, `HEAD`, `404`, `503` до
первого sync и защиту от `../`.

Проверка вручную:

```bash
# полный размер
curl -sI http://127.0.0.1:8095/dl/cores/boot.kg

# докачка
curl -s -H 'Range: bytes=100-199' -D - -o /dev/null \
  http://127.0.0.1:8095/dl/cores/boot.kg
```

## Счётчик посетителей

Сервер считает уникальных клиентов по IP, не сохраняя сами адреса: от нормализованного адреса
(IPv4 — как есть, IPv6 — до /64) считается `HMAC-SHA256` со случайной солью, и в
`data/visitors.json` остаются только 16 hex-символов хеша, соль и итоговое число. Учитываются
только успешные запросы к `/dl/cores/*`.

При новом посетителе в лог пишется `unique visitors: N`; текущее значение отдаёт `/healthz`:

```bash
curl -s http://127.0.0.1:8095/healthz | grep unique_visitors
```

Успешные запросы в лог больше не пишутся — остаются ошибки, sync и счётчик. Удаление
`visitors.json` сбрасывает счётчик; при переносе данных файл копируется вместе с ними
(`tar`/systemd-путь ниже это уже учитывают).

## Ограничения

- Зеркалируется **только то, что отдаёт оригинальный сервер обновления**. Локальных ядер,
  локальной сборки плеера и вообще локальных источников нет: сервер не знает ни про один
  репозиторий, ни про одну папку с исходниками. Всё состояние — это `data/`, его можно
  перенести на другую машину и продолжить раздавать без локальной репы плеера.
- Если оригинальный сервер ещё не опубликовал новый build, зеркало его тоже не увидит.
- Нет подписи: доверие к содержимому такое же, как у официального HTTP-зеркала. sha256
  проверяется, но он берётся из того же индекса.
- Нет автоматической очистки старых версий.
- Нет TLS/авторизации: ставьте сервер в локальную сеть или за VPN.
- Linux/POSIX — основной сценарий (атомарный `rename`, `flock`). На других ОС sync работает,
  но без межпроцессной блокировки.

## Файлы

| Файл | Назначение |
|---|---|
| `mirror.py` | весь сервис: sync + HTTP-сервер |
| `test_mirror.py` | тесты без сети |
| `karabas-mirror.service` | unit для systemd |
| `install-debian.sh` | установка/обновление на Debian |
| `Dockerfile` | контейнер |

## Лицензия

MIT, Copyright (c) 2026 Karabas team — см. [../LICENSE](../LICENSE).
