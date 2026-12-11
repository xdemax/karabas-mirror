# Karabas Go update mirror для Windows

Один `karabas-mirror.exe`, без Python, без установки и без внешних DLL. По умолчанию берёт
ядра и прошивки **напрямую с GitHub** и сам собирает `index.txt`:

```text
https://raw.githubusercontent.com/andykarpov/karabas-go/master/cores/*.kg
https://raw.githubusercontent.com/andykarpov/karabas-go/master/firmware/*.kgfw
https://raw.githubusercontent.com/andykarpov/karabas-go/master/cores.json
```

VPN для этого не нужен. `dl.karabas.uk` используется только в режиме `-source mirror`.

Раздаёт по тем же путям:

Готовые сборки (`dist/` в корне репозитория):

- `dist/karabas-mirror-win64.zip` — x64, Windows 10/11;
- `dist/karabas-mirror-win7-x86.zip` — x86, Windows 7 SP1 / 8 / 10 32-bit
  (собран Go 1.20.14, последней версией Go с поддержкой Windows 7);
- `dist/win64/karabas-mirror.exe`, `dist/win32/karabas-mirror.exe` — то же без архивов;
- `dist/karabas-mirror-win-src.zip` — снимок исходников.

```text
GET /dl/cores/index.txt
GET /dl/cores/<file>.kg?v=<первые 8 hex sha256>
GET /dl/cores/<file>.kgfw?v=<первые 8 hex sha256>
Range: bytes=N-  -> 206 Partial Content
```

По умолчанию:

- порт **8095**;
- данные — в `dl` **рядом с exe**;
- лог — `mirror.log` рядом с exe;
- синхронизация — каждые **10 минут**.

## Быстрый старт

1. Скопируйте `karabas-mirror.exe` в отдельную папку, например `C:\karabas-mirror\`.
2. Запустите `karabas-mirror.exe` (можно двойным щелчком).
3. Windows Firewall спросит про сеть — разрешите (частная сеть).
4. При первом запуске начнётся скачивание ~170 МБ в `C:\karabas-mirror\dl`.
   Пока не закончится, `index.txt` отдаёт `503` — это нормально.

Проверка:

```bat
curl -s http://127.0.0.1:8095/healthz
curl -sI http://127.0.0.1:8095/dl/cores/index.txt
curl -sI http://127.0.0.1:8095/dl/cores/boot.kg
```

Снаружи:

```text
http://<IP-этого-ПК>:8095/dl/cores/index.txt
```

## Файлы рядом с exe

```text
karabas-mirror.exe
mirror.log              # лог, при >10 МБ переименовывается в mirror.log.1
dl\
  index.txt             # индекс, собранный из GitHub (или копия upstream в режиме mirror)
  manifest.json         # кэш проверенных файлов
  state.json            # состояние последнего sync
  *.kg                  # ядра
  karabas_*.kgfw        # прошивки
  *.part                # недокачанные файлы (не отдаются)
  .sync.lock
  visitors.json         # счётчик уникальных посетителей (хеши, без адресов)
```

Всё состояние — в `dl`. Чтобы перенести зеркало на другой ПК, скопируйте `karabas-mirror.exe`
и `dl\`; ничего больше не нужно.

## Параметры

```text
karabas-mirror.exe [-data-dir DIR] [-log-file FILE] [-port 8095] [-bind 0.0.0.0]
                   [-source github|mirror] [-repo OWNER/REPO] [-branch master]
                   [-github-token TOKEN] [-sync-every 10m] [-timeout 10m]
                   [-retries 3] [-verify] [-force] [-no-initial-sync] [-sync]
                   [-upstream URL[,URL]]   # только для -source mirror
```

| Флаг | По умолчанию | Назначение |
|---|---|---|
| `-data-dir` | `dl` рядом с exe | куда качать ядра |
| `-log-file` | `mirror.log` рядом с exe | лог; `""` — только консоль |
| `-port` | `8095` | HTTP-порт |
| `-bind` | `0.0.0.0` | адрес прослушивания |
| `-source` | `github` | `github` — брать с GitHub; `mirror` — с `dl.karabas.uk` |
| `-repo` | `andykarpov/karabas-go` | репозиторий для `-source github` |
| `-branch` | `master` | ветка репозитория |
| `-github-token` | `$GITHUB_TOKEN` | токен для GitHub API (не обязателен) |
| `-sync-every` | `10m` | интервал sync; `0` — выключить |
| `-upstream` | `dl.karabas.uk,karabas.uk` | базы `/dl/cores/` только для `-source mirror` |
| `-timeout` | `10m` | таймаут одного HTTP-запроса/файла |
| `-retries` | `3` | попыток на файл |
| `-verify` | выкл. | перехешировать всё, игнорируя manifest |
| `-force` | выкл. | перекачать все файлы заново |
| `-no-initial-sync` | выкл. | не синхронизировать при старте |
| `-sync` | выкл. | один sync и выход (без сервера) |

Примеры:

```bat
rem только синхронизация, без сервера
karabas-mirror.exe -sync

rem другой порт и папка
karabas-mirror.exe -port 8096 -data-dir D:\karabas\dl

rem перекачать всё
karabas-mirror.exe -sync -force

rem старый режим: тянуть готовый индекс с dl.karabas.uk (нужен VPN)
karabas-mirror.exe -source mirror -upstream http://karabas.uk/dl/cores/
```

## GitHub

По умолчанию `-source github`:

1. читает дерево репозитория через GitHub API;
2. забирает `cores/*.kg`, `firmware/*.kgfw` и `cores.json`;
3. проверяет каждый файл по Git blob SHA из дерева;
4. парсит kgo2 и KGFW и собирает `index.txt` формата 4;
5. раздаёт всё по `/dl/cores/...`.

Если файл уже есть и совпадает с GitHub, он не перекачивается. При первом переключении со
старого режима сервер один раз перехеширует локальные файлы и сравнит с Git blob SHA — то, что
совпало, останется на месте.

GitHub API без токена даёт 60 запросов в час; sync раз в 10 минут — это 6 запросов в час.
Если запусков больше, задайте токен:

```bat
set GITHUB_TOKEN=ghp_...
karabas-mirror.exe
```

или `-github-token ghp_...`. Если GitHub API недоступен, старый `index.txt` продолжает
работать, а сервер раздаёт уже скачанные файлы.

## Автозапуск

Есть два варианта без сторонних программ.

### Планировщик заданий (рекомендуется)

Запустите от администратора:

```bat
install-task.bat
```

Создаётся задача `Karabas Mirror`, которая стартует при загрузке от `SYSTEM` с параметрами
`-data-dir <папка>\dl -log-file <папка>\mirror.log`.

Удалить:

```bat
uninstall-task.bat
```

### Вручную

Планировщик заданий → «Создать задачу» → «Выполнять независимо от того, вошёл ли пользователь» →
триггер «При запуске» → действие «Запуск программы»:

```text
C:\karabas-mirror\karabas-mirror.exe
```

Аргументы:

```text
-data-dir C:\karabas-mirror\dl -log-file C:\karabas-mirror\mirror.log
```

## Firewall

Первый запуск обычно показывает окно Windows Firewall. Если его не было:

```bat
firewall-allow.bat
```

или вручную:

```bat
netsh advfirewall firewall add rule name="Karabas Mirror 8095" dir=in action=allow protocol=TCP localport=8095
```

## Настройка меню Karabas

```c
#define UPD_HOST        "192.168.1.50"
#define UPD_HOST_DIRECT "192.168.1.50"
#define UPD_PATH        "/dl/cores/"
```

Порт в меню задаётся отдельно, в `src/sw/http.c`:

```c
#define HTTP_PORT 8095
```

Если оставить 80, меню будет стучаться на 80-й порт, а не на 8095.

## Сборка

Для x64 нужен Go 1.21+.

На Windows:

```bat
build.bat
```

На Linux (кросс-компиляция):

```sh
./build.sh
```

Получается `karabas-mirror.exe` для Windows x64.

Для **Windows 7 x86** нужен Go **1.20.14** (последний Go с поддержкой Windows 7):

```sh
CGO_ENABLED=0 GOOS=windows GOARCH=386 go build -trimpath -ldflags "-s -w" -o karabas-mirror.exe .
```

Готовый такой exe лежит в `dist/karabas-mirror-win7-x86.zip` и в `dist/win32/karabas-mirror.exe`.
Современным Go 1.21+ можно собрать x86, но он будет требовать Windows 10, а не Windows 7.

Внешних зависимостей нет: Go-бинарник статический, использует только системные DLL Windows.

## Windows 7 x86 (32-bit)

Отдельная сборка для **Windows 7 SP1, 32-bit** (и 8 / 10 32-bit): `dist/win32/karabas-mirror.exe`
или `dist/karabas-mirror-win7-x86.zip`. Собран Go 1.20.14 — последней версией Go с поддержкой
Windows 7.

- Не заменяйте этот exe на x64-версию: на 32-битной Windows она не запустится.
- `karabas-mirror.exe` не подписан; Windows 7 может показать «Неизвестный издатель» — разрешите
  запуск.
- `curl` на Windows 7 может быть не установлен — для проверки достаточно браузера:
  `http://127.0.0.1:8095/healthz`, `http://127.0.0.1:8095/dl/cores/index.txt`.
- GitHub берётся по HTTPS. При ошибке `x509: certificate signed by unknown authority`
  обновите корневые сертификаты Windows 7 (KB931125).
- Если `schtasks` не принимает параметры `install-task.bat`, создайте задачу вручную:
  Планировщик заданий → «Создать задачу» → «Выполнять независимо от того, вошёл ли пользователь» →
  триггер «При запуске» → программа `C:\karabas-mirror\karabas-mirror.exe`, аргументы
  `-data-dir C:\karabas-mirror\dl -log-file C:\karabas-mirror\mirror.log`.

SHA-256 этого exe:

```text
227166396b89c2f1b50dd5bcc49262655006d9561f6575aee1b60b44c641ff16
```

## Счётчик посетителей

Сервер считает уникальных клиентов по IP, не сохраняя сами адреса: от нормализованного адреса
(IPv4 — как есть, IPv6 — до /64) считается `HMAC-SHA256` со случайной солью, и в
`dl\visitors.json` остаются только 16 hex-символов хеша, соль и итоговое число. Учитываются
только успешные запросы к `/dl/cores/*`.

При новом посетителе в `mirror.log` появляется строка `unique visitors: N`, а текущее значение
видно в `/healthz`:

```text
http://127.0.0.1:8095/healthz   ->   "unique_visitors": 12
```

Успешные запросы в лог больше не пишутся — остаются ошибки, sync и счётчик. Удаление
`visitors.json` сбрасывает счётчик; при переносе зеркала файл копируется вместе с папкой `dl`.

## Ограничения

- Только `GET`/`HEAD`, только чтение; загрузить или изменить ядра через сервер нельзя.
- Нет TLS: меню умеет только HTTP, поэтому порт 8095 должен быть обычным HTTP.
- Публичный сервер будут находить сканеры; это нормально. При необходимости ограничьте
  доступ firewall-правилом.
- Старые версии файлов не удаляются автоматически.
- Лог растёт до 10 МБ, затем переименовывается в `mirror.log.1` при следующем запуске.

## Лицензия

MIT, Copyright (c) 2026 Karabas team — см. [../LICENSE](../LICENSE).
