# ros-geo-bgp

Минималистичный BGP-спикер на Go (без внешних зависимостей, образ `FROM scratch` ~7.5 МБ) для **MikroTik RouterOS v7** (в том числе для запуска прямо в `/container` на роутере).

Скачивает базы `geoip.dat` (Protobuf v2ray/sing-box/runetfreedom) и текстовые CIDR-списки, фильтрует по кодам стран/сервисов, агрегирует смежные подсети в минимальный набор CIDR и отдаёт их MikroTik по BGP (RFC 4271). Это позволяет маршрутизировать трафик по странам и сервисам **на аппаратном/ядерном FastTrack** без CPU-нагрузки от `mangle` и `address-list`.

---

## Возможности
- **Минимальный размер и память:** статический бинарник ~7 МБ, потребление RAM в простое ~25–50 МБ.
- **3 независимых источника `geoip.dat`:** URL файла + список кодов через запятую (например `RU, BY, KZ` или `RU-BLOCKED, CLOUDFLARE`) + переключатель вкл/выкл.
- **Свои списки CIDR:** ссылки на `.txt/.lst` списки (по одному URL на строку) и/или ручной ввод префиксов (`1.2.3.0/24`).
- **Агрегация префиксов:** слияние пересекающихся и смежных подсетей уменьшает размер BGP-таблицы в RouterOS.
- **Полноценный BGP (RFC 4271):** 2-байтовый `AS_PATH`, чанки по 200 префиксов, `End-of-RIB`, `Keepalive` 30с, `Hold-Time` 90с, динамический diff (`Withdraw`/`Announce`) без разрыва сессии.
- **Автообновление:** при старте контейнера, раз в 24 часа и вручную кнопкой из веб-интерфейса.

---

## 1. Сборка контейнера

### Вариант А: Локальная сборка через Docker Buildx (для MikroTik и серверов)
Выберите архитектуру вашего роутера:
- **ARMv5 (старые ARM-устройства):** `linux/arm/v5` (`latest-armv5`)
- **RB3011 / hAP ac² / ARM32:** `linux/arm/v7` (`latest-arm`)
- **RB5009 / hAP ax² / hAP ax³ / CCR2004 / ARM64:** `linux/arm64` (`latest-arm64`)
- **CHR / x86_64:** `linux/amd64` (`latest-amd64`)

```bash
# Пример для ARMv5
docker buildx build --platform linux/arm/v5 -t geo-bgp:armv5 --output type=docker,dest=geo-bgp-armv5.tar .

# Пример для ARM32 (RB3011 и т.п.)
docker buildx build --platform linux/arm/v7 -t geo-bgp:armv7 --output type=docker,dest=geo-bgp-armv7.tar .

# Пример для ARM64 (RB5009, hAP ax2/ax3, CCR2004)
docker buildx build --platform linux/arm64 -t geo-bgp:arm64 --output type=docker,dest=geo-bgp-arm64.tar .

# Пример для x86_64 (CHR, Linux-сервер)
docker build -t geo-bgp:amd64 .
```

### Вариант Б: Сборка через GitHub Actions (GHCR)
В репозитории уже настроен [`.github/workflows/build.yml`](.github/workflows/build.yml). При пуше тега `v*` (или ручном запуске `workflow_dispatch`) собираются и публикуются образы для `amd64`, `arm64` и `arm/v7` в GitHub Container Registry (`ghcr.io/<user>/<repo>:latest-<arch>`).

### Вариант В: Быстрый запуск в Docker на Linux-сервере
```bash
docker run -d --name geo-bgp \
  --restart unless-stopped \
  -p 8080:8080 -p 179:179 \
  -v /opt/geo-bgp:/data \
  geo-bgp:amd64
```

---

## 2. Установка контейнера на MikroTik RouterOS v7

1. **Включите режим контейнеров** (один раз, требует подтверждения по питанию или кнопкой Mode на устройстве):
   ```routeros
   /system/device-mode/update container=yes
   ```

2. **Создайте виртуальный интерфейс `veth` и добавьте в бридж для контейнеров:**
   ```routeros
   /interface/bridge/add name=docker
   /ip/address/add address=172.18.0.1/24 interface=docker

   /interface/veth/add name=veth-geobgp address=172.18.0.15/24 gateway=172.18.0.1
   /interface/bridge/port/add bridge=docker interface=veth-geobgp

   # Разрешите контейнеру выход в интернет для скачивания GeoIP-баз
   /ip/firewall/nat/add chain=srcnat action=masquerade src-address=172.18.0.0/24 comment="docker-nat"
   ```

3. **Настройте папку для хранения данных и загрузите образ:**
   - **Из локального `.tar` файла** (загрузите `geo-bgp-armv7.tar` на USB/диск роутера, например в `usb1/docker/`):
     ```routeros
     /container/mounts/add list=geobgp_data src=/usb1/docker/geo_bgp_data dst=/data
     /container/add file=usb1/docker/geo-bgp-armv7.tar interface=veth-geobgp \
       root-dir=usb1/docker/geobgp_root mountlists=geobgp_data \
       dns=172.18.0.1,8.8.8.8 start-on-boot=yes restart-policy=always logging=yes
     ```
   - **Или напрямую из GHCR / Docker Hub:**
     ```routeros
     /container/config/set registry-url=https://ghcr.io tmpdir=usb1/docker/pull
     /container/add remote-image=<user>/geoipbgp:latest-arm interface=veth-geobgp \
       root-dir=usb1/docker/geobgp_root mountlists=geobgp_data \
       dns=172.18.0.1,8.8.8.8 start-on-boot=yes restart-policy=always logging=yes
     ```

4. **Запустите контейнер и (при желании) пробросьте веб-интерфейс в LAN:**
   ```routeros
   /container/start [find where interface=veth-geobgp]
   /ip/firewall/nat/add chain=dstnat action=dst-nat protocol=tcp dst-port=8091 \
     to-addresses=172.18.0.15 to-ports=8080 comment="geobgp-web-ui"
   ```
   Веб-интерфейс будет доступен по адресу `http://<IP_роутера>:8091` (или `http://172.18.0.15:8080`).

---

## 3. Настройка веб-конфигуратора

Откройте веб-панель и заполните поля:
1. **Источники GeoIP `.dat`:**
   - Ссылка (например, `https://cdn.jsdelivr.net/gh/Loyalsoldier/geoip@release/geoip.dat` или `https://github.com/runetfreedom/russia-blocked-geoip/releases/latest/download/geoip.dat`).
   - Коды зон через запятую (например, `RU, BY, KZ, AM, KG, UZ` или `RU-BLOCKED`).
   - Галочка **Включён**.
2. **BGP:**
   - **Next-Hop IP:** IP шлюза, куда отправлять анонсируемые сети (шлюз провайдера или адрес VPN/Mihomo-шлюза).
   - **Local AS:** `64512` (должен совпадать с `remote.as` в MikroTik).
   - **BGP Port:** `179`.
   - **Router ID:** `172.18.0.15` (IP контейнера).
3. **Пиры MikroTik:**
   - Нажмите **+ пир** и укажите:
     - **Имя:** `mikrotik`
     - **Remote addr:** `172.18.0.1` (IP роутера в бридже `docker`)
     - **Remote AS:** `65000` (AS вашего MikroTik)
4. Нажмите **Сохранить и применить**, затем **Обновить базы сейчас**.

---

## 4. Настройка BGP на MikroTik RouterOS v7

1. **Создайте (или проверьте) BGP Instance:**
   ```routeros
   /routing/bgp/instance/add name=bgp-instance-1 as=65000 router-id=172.18.0.1
   ```
2. **Создайте входящий фильтр (подставляет нужный шлюз для всех маршрутов из BGP):**
   ```routeros
   /routing/filter/rule/add chain=bgp-ru-in rule="set gw <IP_ШЛЮЗА>; accept;" comment="geo-bgp next-hop"
   ```
   - **Схема «Белый список» (RU/ЕАЭС напрямую в провайдера, всё остальное в VPN/Mihomo):**
     Укажите `set gw <ШЛЮЗ_ПРОВАЙДЕРА>`, а маршрут `0.0.0.0/0` направьте на ваш VPN/Mihomo-шлюз.
   - **Схема «Чёрный список» (всё в провайдера, только `RU-BLOCKED` в VPN/Mihomo):**
     Укажите `set gw <IP_VPN_ШЛЮЗА>`, а маршрут `0.0.0.0/0` оставьте на провайдере.
3. **Подключите BGP-сессию к контейнеру:**
   ```routeros
   /routing/bgp/connection/add name=geo-bgp instance=bgp-instance-1 \
     remote.address=172.18.0.15/32 remote.as=64512 local.role=ebgp \
     routing-table=main input.filter=bgp-ru-in hold-time=90s keepalive-time=30s
   ```
4. **Проверьте статус сессии и количество маршрутов:**
   ```routeros
   /routing/bgp/session/print
   /ip/route/print count-only where bgp
   ```

---

## Разработка и тесты
```bash
go test -v ./...
go build ./...
```
