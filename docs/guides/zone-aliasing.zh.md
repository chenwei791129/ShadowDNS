# Zone Aliasing 原理

Zone aliasing 是 ShadowDNS 的核心機制：root domain 完整載入記憶體，備援網域只是一個指向 root 的指標，查詢時透過 in-bailiwick rewriting 即時產生「看起來像完整備援 zone」的回應。本頁說明查詢處理管線的四個階段與改寫規則。

## 查詢處理管線

```text
Client query
     |
     v
[ View Matcher ]
     |   依宣告順序評估 match-clients 規則（GeoIP country、
     |   GeoIP ASN、IP/CIDR、any）。First match wins，回傳 view 名稱。
     |
     v
[ Alias Resolver ]
     |   檢查被查詢的 zone 是否為備援 alias。是的話，先把查詢名稱
     |   從 backup.domain 改寫為 root.domain 再查詢，
     |   並記下原始備援名稱供回應使用。
     |
     v
[ Zone Lookup ]
     |   在選定 view 的記憶體 zone tree（map[ownerName][]RR）中
     |   尋找符合的 owner entry，每個 owner name O(1) 查詢。
     |   無精確命中時，嘗試 wildcard 比對：由左而右逐層剝除
     |   label，直到找到 `*.<parent>` entry，或被已存在的名稱
     |   阻擋（見下文）。
     |
     v
[ In-Bailiwick Rewrite ]
     |   把 owner name 改寫回備援網域。RDATA 中含 DNS 名稱的欄位
     |   （CNAME、NS、MX、SRV、SOA、HTTPS、SVCB、DNAME 等 —— 完整
     |   涵蓋清單見下文）：若 target 指向 root zone 內部，改寫為
     |   備援 zone；指向其他位置的 target（例如第三方 CDN 主機名）
     |   保持不變。涵蓋清單以外、RDATA 帶有網域名稱的 record type
     |   會從備援回應中扣留（withheld）。
     |
     v
Response sent to client
```

## 各階段細節

### View Matcher

每個 view 的 `match-clients` 區塊在啟動時編譯為有序的規則 slice。規則由左至右評估，第一條命中 client 來源 IP 的規則決定 view；沒有任何 view 命中時回應 REFUSED。GeoIP 查詢透過記憶體映射讀取 MaxMind mmdb 檔案。每次 SIGHUP reload 都會重新開啟這些檔案，因此每月更新無須重啟即可生效。

### Alias Resolver

查詢時，resolver 對 alias map（啟動時從 `shadowdns.yaml` 的 `aliases` 區段建立）做 **longest-suffix match**。備援 zone entry 是一個薄指標 —— resolver 剝除備援後綴、替換為 root 後綴，把改寫後的名稱交給 zone lookup。原始備援名稱會保留下來，供改寫階段還原。

### Zone Lookup

Zone 資料以 `map[viewName]map[zoneName]*Zone` 儲存，每個 `Zone` 持有 `map[ownerName][]dns.RR`。所有結構在啟動後唯讀，讀取路徑不需要任何鎖。

精確比對找不到紀錄時，ShadowDNS 會從查詢名稱逐一移除 DNS label，並在 map 中查找 `*.<parent>`。以自身資料提供服務的 zone 遵循 RFC 4592：查詢名稱若已存在，就不會得到 wildcard 答案；搜尋遇到第一個存在的上層名稱就會停止。名稱本身或其下層名稱只要有任何類型的紀錄，就算存在。

備援 zone 刻意採用較寬鬆的規則。查詢名稱若在 root zone 或備援 zone 的覆寫紀錄中有 A、AAAA 或 CNAME，就不會得到 wildcard 答案。只有在 root zone 中本身有紀錄的上層名稱才會讓搜尋停止。許多只列在備援 zone 檔的主機名稱得靠 root zone 的 wildcard 才能避免 NXDOMAIN。透過 AXFR 取得備援 zone 的 secondary，可能在 ShadowDNS 給出 wildcard 答案時回應 NXDOMAIN 或 NODATA。

ShadowDNS 支援 CNAME wildcard 合成，並會改寫回應中的 owner name。

除非啟用 [CNAME 鏈收合](cname-chain-collapsing.md)，否則 ShadowDNS 只在同一個 zone 內追蹤 CNAME，最多 8 筆。若目標位於其他 zone，即使該 zone 也由 ShadowDNS 服務，回應仍只包含 CNAME。

查詢 CNAME 以外的類型時，若最後的目標在同一個 zone 內，但沒有所查類型的紀錄，回應會包含 CNAME 與該 zone 的 SOA；目標不存在時，狀態為 NXDOMAIN。Resolver 便能快取這個否定答案（RFC 2308）。若直接查詢目標仍可能得到答案，則只回應 CNAME：已達 8 筆 CNAME、目標位於委派的子網域，或目標有 [ephemeral TXT 紀錄](../ephemeral-api.md)。

ShadowDNS 會另外儲存備援 zone 檔提供的覆寫紀錄。TXT、MX、SRV 覆寫會取代 root 中名稱與類型相同的整組紀錄，wildcard 名稱也適用。

A、AAAA 與 CNAME 紀錄在三種情況下屬於覆寫紀錄：

- Root zone 在該名稱沒有這類紀錄，而且載入備援 zone 的紀錄後，解析結果與未載入時不同。未載入時通常由 wildcard 回答。ShadowDNS 會追蹤兩邊的 CNAME，比較最後的位址或外部名稱。為節省記憶體，結果相同時就不載入這些紀錄，但 wildcard 的 CNAME 鏈所依賴的名稱或 wildcard 例外。略過這些紀錄不影響 IPv4 與 IPv6 位址，但回應可能不含 CNAME，查詢其他類型時也可能得到 wildcard 的紀錄。
- 兩邊的 zone 檔在同一個名稱（包括 wildcard 名稱）都有這類紀錄，但內容不同。比較時會先改寫 root 紀錄中的名稱，並忽略 TTL。備援 zone 的紀錄會一併取代 root 的 A、AAAA 與 CNAME：若備援 zone 只有 A，即使 root 有 AAAA，查詢 AAAA 仍會得到 NODATA。
- CNAME 位於非 wildcard 名稱，且名稱中有以 `_` 開頭的 label，例如 `selector._domainkey`。無論 root 有沒有這個名稱都適用。

備援 zone 的 CNAME 會取代 root 在該名稱的所有紀錄，查詢與 AXFR 都一樣。CNAME 鏈經過的每個名稱都會套用所有覆寫：若 `www` 是指向 apex 的 CNAME，就會得到備援 zone 自己的 apex 位址。

!!! warning "兩邊的檔案都要更新"
    若只更新 root zone 檔的 A、AAAA 或 CNAME，沒有更新備援 zone 檔，兩邊的內容就會不同，備援 zone 會繼續使用舊值。

### In-Bailiwick Rewrite

以下規則適用於從 root zone 繼承的紀錄；覆寫紀錄則依原樣回應。規則刻意保守：

| 對象 | 改寫行為 |
|------|----------|
| Owner name | 一律改寫（依定義必然 in-bailiwick） |
| 涵蓋 record type 的 RDATA DNS 名稱 | 只在指向 root zone 內部時改寫 —— 確保改寫後的名稱也能透過同一套 alias 機制正確解析 |
| 指向外部的 RDATA 名稱（如第三方 CDN 主機名） | 保持不變 |
| A / AAAA | 承載 IP 位址，永不改寫 |
| TXT | RDATA 視為不透明資料，永不改寫 —— 即使內容字串恰好等於 root domain 名稱 |
| 涵蓋清單以外、RDATA 帶有網域名稱的 record type | 從備援 zone 回應中扣留（見下文） |

**涵蓋 record type**（RDATA 名稱欄位會被改寫的類型）為：
`CNAME`（target）、`NS`、`MX`、`PTR`、`SRV`（target）、`SOA`（MNAME/RNAME）、`HTTPS`（target）、`SVCB`（target）、`DNAME`（target）、`NAPTR`（replacement）、`RP`（mbox/txt）、`KX`（exchanger）、`AFSDB`（hostname）、`PX`（map822/mapx400）、`RT`（host）。

### 未涵蓋名稱型 record type 的扣留

RDATA 帶有網域名稱、但**不在**涵蓋清單內的 record type（例如 `RRSIG`、`NSEC` 等 DNSSEC 紀錄，或早期的 mailbox 類型），永遠不會出現在備援 zone 的回應中：若直接送出，owner name 已改寫成備援網域、RDATA 卻仍留著 root domain —— 正好洩漏 alias 機制要隱藏的來源。此時該筆紀錄會被**扣留**（withheld）：該名稱與類型的查詢得到空的 NODATA 回應（不是 NXDOMAIN，也不是 SERVFAIL），日誌記下一筆含 record type 與 owner name 的 warning，zone 內其他紀錄照常服務。「是否帶有網域名稱」由 record type 的 RDATA metadata 推導而來，因此這層保護是 fail-closed —— 未來任何名稱型 record type 在明確加入涵蓋清單之前，預設一律扣留。同一規則也適用於合成的 alias zone transfer（AXFR）；注意當某名稱在 root zone 只透過被扣留的 record type 存在，且沒有備援覆寫紀錄時，轉送出去的 zone 會完全省略該名稱，因此 secondary 對它回應 NXDOMAIN，而 ShadowDNS 自身回應 NODATA。

## SOA 繼承與 zone transfer

- 備援 zone 的 SOA 繼承自 root zone（serial 跟隨 root），因此 slave 能正確偵測變更。
- AXFR（TCP 全量 zone transfer）對 root zone 與 alias zone 都支援；既有 BIND slave 不需任何修改。
- 透過 TCP 的 IXFR 請求會得到完整的 AXFR；透過 UDP 的 AXFR 與 IXFR 會被拒絕。Secondary 必須列在 `allow-transfer` 中並對應到某個 view，取得的是該 view 的 zone 版本。
- 啟動與每次成功 reload 後，ShadowDNS 都會向各 **root** zone 的 apex NS 紀錄所列的名稱伺服器送出 NOTIFY，但不包括 SOA 所指定的主要伺服器，且無論 zone 是否變更都會送出。可用 `--no-notify` 或 `options { notify no; };` 停用。備援 zone 不會送出 NOTIFY，其 secondary 要到下次 SOA refresh 才會檢查 serial。若只改了備援覆寫紀錄，請提高 root zone 的 serial，否則 secondary 不會發現變更。
- NOTIFY 的目標位址**只取自同一 zone 內的 A 與 AAAA 紀錄**。沒有這類紀錄的 name server 會被跳過，並記錄 DEBUG。失敗時於 1、2、4 秒後重試，總時間最多 10 秒。

!!! warning "已知的 AXFR 限制"
    - 若備援 zone 沿用 root zone 的 CNAME，查詢仍會取得同名的 TXT、MX、SRV 覆寫紀錄，但 AXFR 會略過這些紀錄，因為 CNAME 不能與其他同名紀錄並存。ShadowDNS 會依名稱和類型分組，每略過一組就記錄一筆 WARN。

## 設定範例

```yaml
# shadowdns.yaml
aliases:
  example.com:                # root: fully loaded into memory
    members:
      - backup.example.com    # backup: a pointer to example.com
      - mirror.example.com
```

對 `www.backup.example.com` 的 A 查詢，回應與「載入了一份完整的 `backup.example.com` zone」完全相同 —— 但記憶體中只有 `example.com` 一份權威資料。

aliases 的完整規則（唯一性、self-alias 禁止、覆寫紀錄類型限制）見 [shadowdns.yaml](../configuration/shadowdns-yaml.md)。
