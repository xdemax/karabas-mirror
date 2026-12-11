# Karabas update mirror — статус и план

Дата: 2026-12-11.

## Что сделано

### 1. Разобран механизм обновления Karabas

- Клиент (меню Karabas) ходит на `/dl/cores/index.txt`, затем качает `/dl/cores/<file>.kg` и
  `/dl/cores/<file>.kgfw`.
- Поддерживается `Range: bytes=N-`; после обрыва меню продолжает с места остановки (`206`).
- Индекс — tab-separated, format 4:
  - `firmware <tag> <date>`;
  - `fwimage <file> <board> <version> <size> <sha256>`;
  - `core <file> <id> <build> <mask> <size> <sha256> <name> <group>`.
- Штатный источник — `http://dl.karabas.uk/dl/cores/`; без VPN он недоступен.
- Исходники для собственной сборки индекса:
  - `https://github.com/andykarpov/karabas-go/tree/master/cores`;
  - `https://github.com/andykarpov/karabas-go/tree/master/firmware`;
  - `https://raw.githubusercontent.com/andykarpov/karabas-go/master/cores.json`.

### 2. Debian-версия (Python)

Каталог: `linux/`

- `mirror.py` — sync + HTTP-сервер, только стандартная библиотека Python.
- Синхронизация с `dl.karabas.uk` / `karabas.uk`, fallback.
- Файлы и индекс — байт в байт с upstream.
- `index.txt`, `<file>.kg`, `<file>.kgfw`; `Range`/`206`, `HEAD`, `Content-Length`.
- `manifest.json` — кэш mtime + sha256, чтобы не перечитывать 170 МБ каждые 10 минут.
- `/healthz`, лог в journald.
- `systemd`-unit, `install-debian.sh`, порт 8095, данные `/var/lib/karabas-mirror`.
- Проверено на Debian (VPS): 74 файла, индекс 13432 байта, сервис работает, `healthz` OK.

### 3. Windows-версия (Go)

Каталог: `windows/`

- Один `.exe`, без Python, без установки и внешних DLL.
- Два билда:
  - x64 — Windows 10/11, `karabas-mirror-win64.zip`;
  - x86 — Windows 7 SP1 / 8 / 10 32-bit, `karabas-mirror-win7-x86.zip`
    (Go 1.20.14, PE32, target Windows 6.01).
- По умолчанию `-source github`:
  - читает дерево `andykarpov/karabas-go` через GitHub API;
  - качает `cores/*.kg`, `firmware/*.kgfw` и `cores.json`;
  - проверяет файлы по Git blob SHA-1 из дерева;
  - парсит kgo2 и KGFW;
  - сам собирает `index.txt` формата 4.
- Режим `-source mirror` оставлен для `dl.karabas.uk` (нужен VPN).
- Данные — `dl` рядом с exe; лог — `mirror.log` рядом с exe (ротация в `mirror.log.1` при >10 МБ).
- Порт 8095, `GET`/`HEAD`, `Range`/`206`, `healthz`.
- `manifest.json` с `git_sha`, `sha256`, `mtime`.
- `-sync`, `-force`, `-verify`, `-timeout`, `-retries`, `-github-token`, `-repo`, `-branch`.
- Автозапуск: `install-task.bat` (Task Scheduler, SYSTEM), `firewall-allow.bat`.
- Сборка: `build.bat` (x64), `build32-win7.bat` (x86 + Go 1.20), `build.sh` (кросс из Linux).

### 4. Проверка GitHub-режима

- Реальный sync с GitHub: 74 файла; 73 совпали с уже скачанными, обновился только `boot.kg`.
- Сгенерированный `index.txt`:
  - 109 строк, 13432 байта;
  - полностью совпал с официальным индексом, когда тот догнал GitHub;
  - содержит `boot.kg` build `26120822`, `musicplayer.kg` build `26120801`.
- `sha256` скачанных файлов совпали с индексом.
- Проверено под Wine: sync, сервер, `Range 206`, лог в файл.
- На реальной Windows 7 x86 запуск ещё не проверялся.

### 5. Проверка сервера 83.69.2.63

- `http://83.69.2.63:8095/dl/cores/index.txt` — `200`, 13432 байта.
- `healthz`:
  - `version`: `1.0-win`;
  - `upstream`: `http://dl.karabas.uk/dl/cores/`;
  - 74 файла, 170 337 492 байта, last sync 2026-12-08 21:34:57.
- Скачано и сверено:
  - `boot.kg` — `168fdd2c...` — OK;
  - `musicplayer.kg` — `4d1100d2...` — OK;
  - `karabas_go.kgfw` — `b9fcaba0...` — OK.
- Вывод: сервер работает, но там ещё **старый 1.0-win в режиме mirror**.
  Новый GitHub-режим на 83.69.2.63 ещё не развёрнут.

## Что планируется

1. **Развернуть 1.1-win (GitHub) на 83.69.2.63.**
   - остановить старый сервис/процесс;
   - заменить exe на win7-x86 или x64 (зависит от ОС сервера);
   - оставить `dl` (первый sync перехеширует и не будет качать совпавшее);
   - запустить без `-source mirror`;
   - проверить `healthz`: `version 1.1-win`, `upstream github:andykarpov/karabas-go@master`.

2. **Проверить на реальной Windows 7 x86.**
   - запуск `karabas-mirror.exe`;
   - первый sync с GitHub;
   - `healthz`, `index.txt`, скачивание `boot.kg`;
   - `install-task.bat`, `firewall-allow.bat`;
   - при ошибке `x509: certificate signed by unknown authority` — обновить корневые
     сертификаты Windows 7 (KB931125).

3. **DNS/адрес.**
   - `sentinelprime.crazedns.ru` сейчас резолвится не на 83.69.2.63; при необходимости
     перевести A-запись на публичный IP сервера;
   - либо использовать IP напрямую в меню.

4. **Меню Karabas.**
   - `UPD_HOST` / `UPD_HOST_DIRECT` = адрес зеркала;
   - `UPD_PATH = "/dl/cores/"`;
   - сборка с `-DHTTP_PORT=8095`.

5. **Эксплуатация.**
   - `-sync-every 10m`;
   - при частых перезапусках/ручных sync задать `GITHUB_TOKEN` (60 запросов/час без токена);
   - следить за `mirror.log`, `healthz`, свободным местом;
   - старые версии файлов не удаляются автоматически — при необходимости чистка `dl`;
   - при росте нагрузки — rate limit/firewall (сейчас лимита подключений нет).

6. **Совместимость Debian/Windows.**
   - Debian-версия пока остаётся на `dl.karabas.uk`;
   - можно позже перенести и её на GitHub-режим, чтобы обе раздавали одинаковый индекс.

## Готовые файлы

Корень репозитория: `/home/demo/Загрузки/karabas_go/update server/`
(монорепо: `linux/`, `windows/`, `dist/`, общий `README.md`).

```text
dist/karabas-mirror-win7-x86.zip            # Win7 x86
dist/karabas-mirror-win64.zip               # x64
dist/karabas-mirror-win-src.zip             # исходники
dist/win32/karabas-mirror.exe               # готовый x86 без архива
dist/win64/karabas-mirror.exe               # готовый x64 без архива
```

SHA-256 (актуальные):

```text
c71d4734d287c4427e6cad68ef4f85a03eb62d5bb9ba1be67e27cf16acd0fca4  karabas-mirror-win7-x86.zip
6cbd697656d6dc1478152d5d131f3b86feb05ec3694f31c15eabb5d9fb41366b  karabas-mirror.exe (x86)
2731299f178f73cfe7d49598e36390bf489e2400167fdb45b34bc492c106bd99  karabas-mirror.exe (x64)
bca80983c0cd3da0dd2c5d897d527250b8c2907d8706d4113169d302bedb1c82  karabas-mirror-win64.zip
18813dbe56bd06e3e485404f47c5c0eaacf11ad017ddb447ed68f89c0bb7819c  karabas-mirror-win-src.zip
```

## Снимок

Снимок старой раскладки (два отдельных каталога) остался вне репозитория:

```text
/home/demo/Загрузки/player/karabas-mirror-snapshot-2026-12-11.tar.gz
/home/demo/Загрузки/player/SHA256SUMS
```

После объединения в монорепо файлы лежат в `linux/`, `windows/`, `dist/`;
`SHA256SUMS` от старой раскладки к новой не применим.

