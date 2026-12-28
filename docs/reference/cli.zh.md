# CLI 參考

所有 flag 都只在啟動時解析一次。SIGHUP 會依啟動時記錄的路徑重新讀取 `named.conf`、統一設定檔（`--config`）與 zone file，但**不會**重新解析 flag —— 要改 flag 值必須重啟 process。

## 啟動 flag

| Flag | 預設值 | 必填 | 說明 |
|------|--------|------|------|
| `--named-conf` | — | 是 | `named.conf` 路徑。其中的 `geoip-directory` 選項控制 mmdb 檔案的讀取位置。 |
| `--config` | — | 是 | 統一 ShadowDNS YAML 設定檔路徑（`aliases`、`ephemeral_api` 與 `doh` 區段），見 [shadowdns.yaml](../configuration/shadowdns-yaml.md)。 |
| `--listen` | `:53` | 否 | UDP/TCP 監聽位址。含 host 的形式（如 `127.0.0.1:53`、IPv6 bracket 字面值 `[::1]:53`）會覆寫 `named.conf` 的 `listen-on`/`listen-on-v6`，只綁定該單一位址；不含 host 的 `:PORT` 形式則把 port 套用到 `listen-on`（IPv4）與 `listen-on-v6`（IPv6）位址的聯集 —— `listen-on` 不存在時使用所有 IPv4 介面位址，`listen-on-v6` 為 opt-in（不存在就沒有 IPv6 listener）。 |
| `--log-file` | （空，輸出到 stderr） | 否 | 將輸出寫入指定檔案（`O_APPEND\|O_CREATE`，mode 0640），不再輸出到 stderr。無法開啟檔案時啟動失敗。送 SIGUSR1 讓 daemon 重開檔案（供 logrotate postrotate 使用）。 |
| `--metrics-addr` | `:9153` | 否 | Prometheus `/metrics` HTTP 監聽位址，空字串停用。 |
| `--pprof-enable` | `false` | 否 | 在 metrics HTTP server 上開放 `/debug/pprof/` 端點，需要 `--metrics-addr` 非空。只在啟動時讀取，SIGHUP 不會改變其值。**只應在受信任網路或 loopback 綁定下啟用**：pprof 沒有驗證機制，會回傳 debugger 等級的 runtime 狀態，CPU/trace profile 端點還可被用來讓 process 停頓指定時長。 |
| `--ecs-enable` | `false` | 否 | 啟用 RFC 7871 EDNS Client Subnet 處理。查詢中合法的 ECS option 會驅動 GeoIP view 選擇（僅 country/ASN 規則；IP/CIDR ACL 規則永遠以真實來源 IP 評估），回應會 echo ECS option 且 scope 等於 source prefix length。預設關閉：查詢中的 ECS option 一律忽略、回應不帶 ECS option，行為與 BIND 一致。只在啟動時讀取，SIGHUP 不會改變其值。 |
| `--reload-verify` | `hash` | 否 | SIGHUP 偵測 zone 檔變更的方式：`hash`（預設，可安全搭配 `rsync -avc --inplace`）、`size`（只比對修改時間與檔案大小，不讀取內容）、`none`（一律完整重建）。`hash` 與 `size` 也會檢查透過 `$INCLUDE` 引入的檔案。 |
| `--dry-run` | `false` | 否 | 載入設定與 zone、輸出摘要後結束，不開啟 listener。 |
| `--no-notify` | （未指定） | 否 | 停用整個 process 生命週期的 NOTIFY 發送。未指定時 NOTIFY 依 `named.conf` 的 `options.notify`（預設啟用）；指定時覆寫設定檔指令，且跨 SIGHUP reload 持續有效。 |
| `--no-color` | `false` | 否 | 強制無色 log 輸出。同時尊重 [`NO_COLOR`](https://no-color.org) 環境變數；非 TTY 的 stderr 也會自動偵測並停用色彩。 |
| `-v`, `--version` | `false` | 否 | 印出版本後結束。 |

### NOTIFY 優先序

flag 與設定檔指令同時存在時的規則：

1. 明確指定 `--no-notify` flag → NOTIFY 在 process 生命週期內停用
2. 否則以 `named.conf` 的 `options.notify` 為準（`yes` 或 `no`）
3. 否則 NOTIFY 預設啟用

`--no-notify` 刻意設計成「只能關」—— 要重新啟用 NOTIFY，請拿掉 flag 後重啟，避免 `--no-notify=false` 這種雙重否定造成混淆。

## Subcommand

### shadowdns reload

```bash
shadowdns reload --named-conf /etc/shadowdns/named.conf
```

依 `named.conf` 中設定的 pid-file 找到運行中的伺服器並送 SIGHUP。只接受 `--named-conf`，伺服器啟動用的 flag 會被拒絕。

未設定 `pid-file`、無法讀取檔案或程序不存在時，指令會回傳非零結束碼。結束碼 0 只代表已送出 SIGHUP。請查看日誌或 `shadowdns_reload_total` 確認 reload 是否成功。

### shadowdns prune-backup

```bash
shadowdns prune-backup \
    --named-conf /etc/shadowdns/named.conf \
    --config /etc/shadowdns/shadowdns.yaml \
    [--apply]
```

離線比對備援 zone file 與其 alias 的 root zone，回報冗餘紀錄（預設 dry-run），加上 `--apply` 時改寫檔案。不開啟 socket，也不對運行中的伺服器發送 signal。

比對邏輯：

- 備援 zone 可在任何名稱覆寫 `TXT`、`MX`、`SRV`。非 wildcard 名稱中含有以 `_` 開頭的 label 時，也可覆寫 `CNAME`。若 `A`、`AAAA`、`CNAME` 與 root zone 同名紀錄的內容不同，或 root zone 沒有這類紀錄且指向的結果與 root zone 的回應不同，備援 zone 的這類紀錄也屬於覆寫。見 [Zone Lookup](../guides/zone-aliasing.md#zone-lookup)。
- 對 `named.conf` 中宣告的每組 `(view, backup-zone)`，與同一 view 的 root 對應 zone 比對。
- 若該 view 沒有宣告 root zone，仍會處理備援 zone：除了可覆寫類型、`SOA` 與 apex `NS`，其餘紀錄全部標記，並以一行 INFO 回報 `root-less mode`。
- 不屬於覆寫的紀錄標記為冗餘，但下述共用檔案除外。
- 可覆寫類型只有在整個 RRSet 與「root 的紀錄改寫成備援網域後的結果」一致（忽略 TTL 與順序）時才標記。例如 root 為 `example.com`、備援為 `example.net`，兩邊都寫 `MX 10 mail.example.com.` 時會保留，因為 root 的紀錄會以 `mail.example.net.` 回應。
- `SOA` 與 apex `NS` RRSet 永遠保留，確保 zone file 維持 RFC 1035 有效。
- 以空白開頭的紀錄沿用上一筆紀錄的 owner。若同一檔案內沒有上一筆，或寫出 owner 的那一行要刪除、但沿用它的紀錄要保留，指令會報錯並停止。請在該筆紀錄寫出 owner。
- `--apply` 時每個改寫的檔案以原子方式替換，改寫前的副本保留在 `<path>.bak`。替換後的檔案會保留原檔的擁有者（uid/gid）與權限位元，因此非 root 的 daemon 在改寫後仍保有讀取權限。若備援路徑是 symlink，會回報錯誤拒絕處理，而非把它壓平成一般檔案。
- `$GENERATE` 行一律保留，不進行比對；若備援 zone 或 root zone 中有這類指令會產生可覆寫類型的紀錄，備援 zone 中該類型的可覆寫紀錄也全部保留；此規則把 `A`、`AAAA`、`CNAME` 視為同一種可覆寫類型。只要任一 zone 有 `$GENERATE` 行，root zone 所沒有的名稱上的 `A`、`AAAA`、`CNAME` 紀錄也會保留。備援 zone 的每一行 `$GENERATE` 會以一行 INFO 回報，供人工檢視。
- 若 root zone 或獨立 zone 也讀取同一個檔案（例如透過 `$INCLUDE`），其中的紀錄都會保留。若有多個備援 zone 或 view 讀取同一個檔案，或同一個 zone 重複讀取，則保留其中的可覆寫類型，以及 `A`、`AAAA`、`CNAME` 與 `NS` 紀錄。因此保留冗餘紀錄的檔案，會各以一行 WARN 列出。
- 若非 wildcard 名稱中有以 `_` 開頭的 label，則保留指向備援 zone 內的 `CNAME`。若有任何 zone 在含 `_` 開頭 label 的 origin 下讀取某個檔案，該檔案中的 `CNAME` 會全部保留。

使用 `--apply` 前：

- 請先不加 `--apply` 執行一次。指令會逐組改寫檔案，若中途出錯，請從 `.bak` 還原先前已改寫的檔案。
- 改寫檔案時，也會移除其中的空白行與只有註解的行。Dry-run 不會列出這些行。
- 既有的 `<path>.bak` 會被覆寫。若需要最初的版本，請先另存。
- 找到冗餘紀錄不會改變 exit code。請查看輸出：每筆紀錄一行 `file:start-end owner type rdata`，沒有時顯示 `no redundant records found`。

### shadowdns completion

```bash
shadowdns completion bash|zsh|fish
```

產生指定 shell 的自動補全 script。`.deb` 套件安裝時已自動帶入三種 shell 的 completion。

## Signal

| Signal | 行為 |
|--------|------|
| `SIGHUP` | 熱重載：重新讀取 `named.conf`、`shadowdns.yaml` 與 zone file；有設定 `geoip-directory` 時也重新讀取 GeoIP mmdb。失敗時保持先前狀態。 |
| `SIGTERM`、`SIGINT` | 平順停止服務。Metrics、Ephemeral API 與 DoH 伺服器各有最多 5 秒完成處理中的請求。 |
| `SIGUSR1` | 重新開啟 `--log-file` 和查詢日誌的檔案描述元（供 logrotate 的 postrotate 使用）。若無法重新開啟，ShadowDNS 會記錄 ERROR，並繼續寫入舊檔案。 |
