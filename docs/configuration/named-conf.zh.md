# named.conf 相容性

ShadowDNS 直接讀取既有的 BIND `named.conf`，不需要轉換格式。本頁說明支援的指令範圍、view 比對語意、RRL 與 query logging 設定、分層容忍契約，以及會被拒絕的指令。

## 分層容忍契約

ShadowDNS 是 BIND `named.conf` 的 **drop-in** 讀取器：只要設定語法合法就能載入，並以四個層級之一回應每個構造，讓行為可預測、不必靠試誤摸索。其指導原則是 **fail-closed** —— 無法評估存取規則時，ShadowDNS 會從嚴處理，但有[一項例外](#fail-closed-doctrine)。

| 層級 | ShadowDNS 的處理 | 代表性構造 |
|------|------------------|------------|
| **Silent**（DEBUG／不記錄） | 消化並忽略該構造，不產生操作者可見的雜訊 | 頂層或 view 範圍內未識別的非存取控制、非控制平面指令（`masters`、`dnssec-enable`……）；`zone` 區塊內的存取控制指令（跳過，仍不強制）；經由內建 channel（`default_syslog`、`null`……）停用 query logging |
| **INFO** | 跳過並記錄一筆 INFO —— 純資訊性，通常無需動作 | recursion 家族指令（`recursion`、`forwarders`、`dnssec-validation`）；`type` 非 `master` 的 zone，包括同義的 `primary`（被丟棄，`file` 永不開啟；若要服務該 zone，請將 `primary` 改為 `master`） |
| **WARN** | 跳過／丟棄並記錄 WARN —— 建議檢視 | **top level 或 view 範圍**的存取控制指令（`allow-query`、`allow-recursion`、`allow-transfer`、`allow-update`、`allow-notify`、`blackhole`），附「does not enforce」訊息；ShadowDNS 未實作的控制平面／安全指令（`controls`、`key`、`server`、`statistics-channels`、`trusted-keys`、`managed-keys`、`trust-anchors`），附「has no effect」訊息；未知的 `match-clients` token（丟棄，fail-closed）；未定義或成環的 `acl` 參照（fail-closed）；以保留內建名（`any`／`none`／`localhost`／`localnets`）定義的 `acl`（忽略 —— 參照解析為內建）；與結構性關鍵字（`view`、`zone`、`options`、…）僅差一個編輯距離的指令（視為打字錯誤，跳過並附建議更正）；重複的 `acl` / `options` / 頂層 zone 名稱（最後一筆為準）；不支援的 `listen-on` token；`qps-scale` 與 view 範圍的 `rate-limit`；非最後一個的 `any` view |
| **fail-closed（fatal）** | 中止啟動並回報錯誤，可得知位置時會指出檔案與行號 | 真正的語法錯誤（括號不對稱、缺終止 `;`、未封閉區塊）；格式錯誤的 `geoip asnum`（無前綴 `AS<數字>`）；非 2 字母 ISO 3166-1 的 `geoip country` 碼；view 使用 `geoip` 規則但未設 `geoip-directory`；view 區塊與頂層 zone 混用；options 範圍的 `allow-transfer` 或 `exempt-clients` 含有 IP、CIDR 以外的內容；`include` 循環；root zone 沒有 SOA 記錄 |

在 `options` 區塊內，ShadowDNS 遇到不認得的指令會記錄 WARN（`unknown option in options block`）後略過，包括 `forwarders`、`dnssec-validation`、`dnssec-enable` 與 `allow-query`。上表的 Silent 與 INFO 層級適用於頂層或 view 內的指令。若有多個 `options` 區塊，只採用最後一個，不會合併。

### Fail-closed doctrine

fail-closed doctrine 專門規範 WARN 層：當 `match-clients` 清單（或 `acl` body）的某個存取控制元素無法評估 —— 未知 token、參照到未定義的具名 ACL、或參照成環 —— **正向**元素會被丟棄並視為**永不命中**，絕不視為**匹配所有人**。**否定**的無法評估元素（例如 `!undefined-acl`）則改以一個標記取代，拒絕所有比對到該位置的 client：若直接丟棄，後續的 `any` 就會匹配所有人。寫在它前面的元素仍然有效。同樣的取代也適用於**否定參照所指的 acl 解析後變成空清單**的情況 —— 無論該 acl 是宣告為空，或因其成員自身被 fail-closed 丟棄而變空 —— 因為一個被悄悄丟棄的排除同樣會放寬清單。所以完全由無法評估的元素組成的 view 不服務任何 client，而非匹配所有人。

!!! warning "排除條件內的規則失效時，可能放寬存取"
    拒絕標記只保護它所在的清單。若失效的規則位於被否定的 ACL 或巢狀群組內，排除範圍可能縮小。若 `acl "blocked"` 含有一個有效位址和一個拼錯的名稱，`! blocked; any;` 仍會排除該位址，但會放行拼錯名稱原本要排除的 client。使用排除條件前，請先解決所有關於 `acl` 參照的 WARN。

ShadowDNS **唯一會強制**的存取控制指令是 **options 範圍的 `allow-transfer`**，它就是 AXFR ACL（scope 區分見[從 BIND 遷移](../migration.md#存取控制模型差異)）。view 或 zone 範圍的 `allow-*` 指令落在上述 WARN 層，不會被強制。

## 支援的 options 指令

`options` 區塊支援：`directory`、`geoip-directory`、`listen-on`、`listen-on-v6`、`allow-transfer`、`recursion`、`minimal-responses`、`version`、`hostname`、`transfer-format`、`notify`、`pid-file`、`rate-limit`。

ShadowDNS 接受 `recursion`、`minimal-responses`、`version`、`hostname` 與 `transfer-format`，但這些設定不會生效。遞迴查詢一律停用，回應一律精簡，所有 CHAOS 類別的查詢（包括 `version.bind` 與 `hostname.bind`）都會收到 REFUSED。

`geoip-directory` **只在使用 geo 規則時必填**：只要任一 view 的 `match-clients` 含 `geoip country` / `geoip asnum` 規則就必須設定，違反時啟動失敗，錯誤訊息會指出第一個違規的 view。有設定時（即使沒有 geo 規則）mmdb 檔案照常載入與驗證；省略 `geoip-directory` 與設為空字串（`geoip-directory "";`）等價，皆視為未設定。詳見 [GeoIP 資料庫](geoip.md)。

### allow-transfer

只接受 IP 位址與 CIDR。`any`、`none`、`localhost`、具名 ACL、`!` 與 `key` 都會讓啟動失敗，並出現 `allow-transfer: invalid IP or CIDR "none"` 之類的錯誤。若要拒絕所有 zone transfer，請省略此指令或保留空清單。

### pid-file

`pid-file "<path>";` 指定 ShadowDNS 寫入程序 ID 的位置。若未設定，ShadowDNS 不會寫檔，`shadowdns reload` 也就找不到伺服器。ShadowDNS 在綁定監聽位址後寫入檔案，正常結束時移除。寫入失敗時只記錄 WARN，伺服器仍會繼續執行。

### listen-on（IPv4）

- 支援 `listen-on { any; };` 與明確的 IPv4 位址清單，採逐位址綁定。`any` 不含 link-local 位址（`169.254.0.0/16`），需要時請明確列出。
- 個別位址綁定失敗（例如某個 `127.0.0.x` alias 被 `systemd-resolved` 佔用）只記 WARN 後跳過；只要至少一個 listener 綁定成功，伺服器即可啟動。
- `--listen` flag 與 `listen-on` 的優先序規則詳見[從 BIND 遷移](../migration.md)。

### listen-on-v6（IPv6）

- 與 IPv4 相同的逐位址綁定模型。
- 支援的 token：`any`（列舉本機 IPv6 介面位址，排除需要 zone index 的 link-local `fe80::/10`，但包含 loopback `::1`）、`none`、明確的 IPv6 位址字面值（如 `2001:db8::1`）。
- IPv6 為 **opt-in**：沒有 `listen-on-v6` 區塊就不開 IPv6 listener，純 IPv4 部署不受影響。
- 大括號內不支援的 token（IPv4 字面值、排除語法 `!addr`、ACL 名稱）記 WARN 後跳過，不會導致啟動失敗。
- 這兩個指令若在大括號前加上 `port N`，或在 `!` 後加空格（`! 192.0.2.1`），都會因語法錯誤而無法啟動。

## View 與 match-clients

```text
view "<name>" {
    match-clients { ... };
    ...
};
```

- 採 **first-match** 語意（與 BIND 相同）：address-match-list 依宣告順序評估，**第一個命中**的元素決定結果 —— 正向元素選中該 view，否定元素（`!`）命中則**拒絕**該 view（評估落到下一個 view）。若沒有任何元素命中，則不選中該 view。
- 沒有任何 view 命中時回應 **REFUSED**。
- 支援的元素形式：

| 元素 | 範例 | 比對對象 |
|----------|------|------|
| GeoIP country | `geoip country TW` | geo 查詢位址的國別 |
| GeoIP ASN | `geoip asnum "AS64500 Example ISP"` | geo 查詢位址的 AS 編號 |
| 單一 IPv4 位址 | `192.0.2.10` | 來源 IP |
| IPv4 CIDR | `198.51.100.0/24` | 來源 IP |
| 具名 acl 參照 | `internal` | 被參照的 `acl` 所比對的內容 |
| 巢狀群組 | `{ 192.0.2.0/24; 198.51.100.0/24; }` | 群組自身的有序清單 |
| 否定 | `! 192.0.2.0/24` | 反轉：命中的 client 會被**拒絕** |
| `any` | `any` | 所有 client（catch-all） |
| `none` | `none` | 不命中任何 client |
| `localhost` | `localhost` | 伺服器自身的位址 |
| `localnets` | `localnets` | 伺服器各介面所屬的網段 |

GeoIP country/ASN 元素比對 geo 查詢位址（有 [ECS](../guides/ecs.md) 衍生位址時用它，否則用來源 IP）；所有位址元素一律比對傳輸層來源 IP，因此偽造的 ECS 位址永遠無法滿足 IP 或 CIDR 規則。具名 acl 則依其內含的元素而定：用於存取控制的 acl 不要放入 `geoip` 規則。

!!! warning "`any` view 必須宣告在最後"
    `match-clients` 含 `any;` 的 view 會命中**所有** client。若它排在更精確的 view（如 GeoIP view）之前，後者永遠不會被評估。ShadowDNS 啟動時會對「非最後一個 view 使用 `any`」記 WARN，但不會阻止啟動。

!!! warning "ASN 描述字串格式"
    `geoip asnum` 的字串必須符合 `"AS<數字> <描述>"` 格式（解析規則為 `^AS(\d+)\s`），描述文字會被忽略。不以 `AS` + 數字 + 空白開頭的字串（例如缺少 `AS` 前綴的 `"64500"`）會導致啟動失敗。

!!! warning "國別碼格式"
    `geoip country` 碼必須是 2 字母的 ISO 3166-1 alpha-2 碼（例如 `TW`、`US`），比對時不分大小寫。非恰好兩個字母的碼（例如 `usa`、數字、CIDR）會導致啟動失敗，而非退化成永遠不命中的規則。

### 具名 ACL

用頂層 `acl` 區塊定義可重用的 client 群組，再於任一 view 的 `match-clients`（或另一個 `acl`）以名稱參照：

```text
acl "internal" {
    10.0.0.0/8;
    192.0.2.0/24;
};

view "internal" {
    match-clients { internal; };
    // ...
};

view "external" {
    match-clients { ! internal; any; };   // 除 internal 以外的所有人
    // ...
};
```

- `acl` body 使用與 `match-clients` **相同的元素文法** —— 包含 `geoip` 規則、`!` 否定、巢狀群組、內建 ACL，以及對其他具名 ACL 的參照。
- 參照會解析為被參照 acl 的清單並遞迴評估；前綴 `!` 會否定整個參照。
- **未定義的參照採 fail-closed**：正向參照到沒有 `acl` 定義的名稱時會被丟棄並記 WARN 且永不命中 —— 該 view 不服務任何 client，而非匹配所有人。**否定**的未定義參照（`!name`）則以拒絕標記取代而非丟棄，使它所表達的排除語意不會悄悄放寬存取。否定參照所指的 acl 解析後為**空**清單時（宣告為空，或因成員自身被丟棄而變空），也以相同方式、基於相同理由取代。
- 參照**環**（`a` → `b` → `a`）會被斷開並記 WARN。
- **重名**的 `acl` 以**最後一筆**定義為準並記 WARN。

!!! note "`localhost` / `localnets` 於載入時解析"
    `localhost`（伺服器自身位址）與 `localnets`（直接連接的網段）兩個內建 ACL，會在載入設定時從主機網路介面列舉展開，並於每次 reload 重新列舉。

## 無 view 形態（隱含 `_default` view）

ShadowDNS 不要求設定任何 `view` 區塊。你可以在所有 `view` 區塊之外，於 `named.conf` 或其任一 `include` 檔中直接宣告頂層 zone。

在 Debian/Ubuntu 上，設定慣例會拆成 `named.conf` / `named.conf.options` / `named.conf.local` 的 include 結構。最上層的 `named.conf` 只負責拉進另外兩個檔：

```text
// named.conf
include "named.conf.options";
include "named.conf.local";
```

```text
// named.conf.options
options {
    directory   "/etc/bind";
    listen-on   { any; };
    recursion   no;
};
```

```text
// named.conf.local
zone "example.com" {
    type master;
    file "db.example.com";
};

zone "example.net" {
    type master;
    file "db.example.net";
};
```

此處的 `directory "/etc/bind"` 為 Debian 慣用（權威 zone 檔放設定同層）。

頂層 zone 的 zone-body 規則與 view 內 zone **完全相同**：僅支援 `type master`，且相對 `file` 路徑沿用解析期的語意。

ShadowDNS 載入所有檔案後，才依 `options.directory` 解析 zone 的相對 `file` 路徑，因此宣告順序不影響結果。`logging{}` 中的相對路徑則只有在 `options` 寫在前面時才會使用 `options.directory`。

### `_default` view 如何合成

當整份設定（含所有 `include`）**沒有任何 `view` 區塊**、但有**至少一個頂層 zone** 時，ShadowDNS 會合成一個名為 `_default` 的 view：

- 其 `match-clients` 等同 `{ any; }` —— 匹配所有來源 IP。
- 依宣告順序包含所有頂層 zone。

這對齊 BIND 在無 view 時的行為。

### 不需要 GeoIP

合成的 `_default` view 只含 `any` 規則、**不含 geo 規則**，因此無 view 形態完全不需要設定 `geoip-directory`，也不需要任何 mmdb 檔。這正是 [GeoIP 資料庫](geoip.md#未載入-geoip-時)所述的條件式需求行為。

### 混用 view 與頂層 zone 是啟動錯誤

當設定中同時存在**任何 `view` 區塊**與**任何頂層 zone**（不論宣告順序、不論分散在哪些檔案），ShadowDNS 啟動失敗並回致命錯誤。訊息會指出第一個頂層 zone（其名稱、來源檔案路徑與行號）。這對齊 BIND「一旦使用 view，所有 zone 都必須在 view 內」的規則。

### 頂層 zone 重名

重複的頂層 zone 名稱**不會 fatal** —— 全部條目都會保留。合成時，ShadowDNS 對每個重複名稱輸出一條 Warn，列出該名稱所有宣告的位置，並說明服務時以**最後一筆宣告為準**。

!!! warning "從無 view BIND 遷移的兩個表面差異"
    - **Query log：**每一行會多出 `view _default:` 子句，而無 view 設定下的 BIND 查詢日誌不含 view 子句。下游 log 解析器需留意這多出的欄位。
    - **Prometheus metrics：**view label 會出現 `_default` 值。

## Response Rate Limiting（RRL）

RRL 透過 BIND 相容的 `rate-limit { ... }` 區塊設定，**只支援放在全域 `options` 內** —— 放在 `view` 區塊內會被警告並忽略（v1 不支援 per-view rate limiting）。

RRL 只套用於 **UDP 回應**；TCP 回應永不限速。

每項限制都按帳戶計算。帳戶由用戶端前綴、回應類別與名稱組成：一般回應使用查詢名稱，wildcard 回應使用 wildcard owner，NXDOMAIN 與 NODATA 使用 zone origin。同一前綴的錯誤回應共用一個帳戶。每個帳戶的初始額度為 `window` × 速率，之後每秒依設定的速率補回額度，因此短時間內可能超過每秒上限。

| 子選項 | 預設值 | 說明 |
|--------|------|------|
| `responses-per-second` | `0`（不限） | 一般回應的上限 |
| `referrals-per-second` | `responses-per-second` | 僅為 BIND 相容性而解析；ShadowDNS 不發 referral，因此永不觸發 |
| `nodata-per-second` | `responses-per-second` | NODATA 回應的上限 |
| `nxdomains-per-second` | `responses-per-second` | NXDOMAIN 回應的上限 |
| `errors-per-second` | `responses-per-second` | 錯誤回應（SERVFAIL、REFUSED 等）的上限 |
| `all-per-second` | `0`（不限） | 每個 client prefix 所有類別合計的上限 |
| `window` | `15` | 追蹤視窗，單位為秒（1–3600） |
| `slip` | `2` | 超限時改用截斷回應（TC=1）而非直接丟棄的頻率，讓解析器能改用 TCP 重試（0–10）：`0` 全部丟棄，`1` 全部截斷，`n` 從第一筆起每 `n` 筆截斷一筆 |
| `ipv4-prefix-length` | `24` | client 分組用的 IPv4 prefix 長度 |
| `ipv6-prefix-length` | `56` | client 分組用的 IPv6 prefix 長度 |
| `exempt-clients` | 空 | 豁免限速的 IP 位址與 CIDR；其他 token 會讓啟動失敗 |
| `log-only` | `no` | 試行模式：回應照常送出，超限的回應只計入[指標](../operations/monitoring.md#速率限制指標)，不寫入日誌 |
| `max-table-size` | `20000` | 追蹤的帳戶數量上限（約略值） |
| `min-table-size` | `500` | 啟動時預留的帳戶空間；大於 `max-table-size` 時啟動失敗 |

重新載入成功後會重設所有帳戶。

`qps-scale` **不支援**，會被警告並忽略。

## Query logging（BIND 格式）

ShadowDNS 解析標準的 `logging{}` 區塊（`channel` 的 `file`、`severity`、`print-*` 設定及 `category queries`）。每筆符合 view 的查詢都會依 BIND 的 queries 類別格式寫入一行，既有的日誌解析器可繼續使用。

- 輪替交由 logrotate + SIGUSR1 處理；BIND 內建的 `versions`/`size` 參數會被警告並忽略。
- SIGUSR1 會連同 `--log-file` 一起重開 query log 檔。
- SIGHUP reload 會重新套用 `logging{}` 變更：路徑與 `print-*` 選項的修改不需重啟即可生效。
- 只有根 `named.conf` 中的 `logging{}` 會生效。寫在引入檔案中的區塊仍須符合語法，但不會套用；若該區塊原本會啟用查詢日誌，則會記錄 WARN。

### 何時啟用 query logging

`category queries` 必須指向以 `file` 為目的地的 channel。列出多個 channel 時，由第一個已宣告的決定：若為 file channel 就使用它，並忽略其餘；若為其他種類，則停用 query logging。下列情況不會啟用 query logging，但伺服器仍會啟動：

- 沒有 `category queries`，或決定用的 channel 是 `null` 或其他內建 channel；
- 該 channel 寫往 `syslog` 或 `stderr`（WARN）；
- 其 `severity` 為 `notice`、`warning`、`error` 或 `critical`（WARN）。

`print-time` 預設為 `yes`，也接受 `no`、`local`、`iso8601` 與 `iso8601-utc`。`print-category` 與 `print-severity` 預設為 `no`。`--dry-run` 摘要的 `query_log` 欄位會顯示是否啟用，或未啟用的原因。

ShadowDNS 以 `0640` 權限建立檔案。若無法開啟檔案，啟動或 reload 就會失敗；reload 失敗時會保留原本的狀態。

!!! warning "`--dry-run` 也會建立 query log 檔"
    請以服務使用者執行。若檔案由 root 建立，服務可能無法開啟自己的日誌。

### 行格式

所有 `print-*` 選項都開啟時：

```text
<time> queries: info: client @0x<hex> <ip>#<port> (<qname>): view <view>: query: <qname> <class> <type> <flags> (<local-ip>)
```

- Flag 依序為 `+` 或 `-`（要求遞迴）、`E(<version>)`（EDNS）、`T`（TCP）、`D`（DNSSEC OK）、`C`（checking disabled）與 `K`（cookie）。不會輸出 BIND 的 `S` 與 `V`。DoH 查詢也會顯示 `T`。
- `@0x<hex>` 是流水號，不是 BIND client 物件的位址。
- 查詢符合 view 時就會記錄，即使之後因找不到對應的 zone 而回應 REFUSED。沒有符合任何 view 的查詢、CHAOS 查詢、格式錯誤的查詢，以及遭 `allow-transfer` 拒絕的 zone transfer 都不會記錄。

## 指令處理摘要

ShadowDNS 遇到的每個 BIND 指令都會落到[分層容忍契約](#分層容忍契約)的四個層級之一。下表摘錄操作者最常詢問的情況：

| 指令 | 層級 | 行為 |
|------|------|------|
| `type primary`、`type slave`、`type forward` zone | INFO | 略過該 zone，不開啟其 `file`，繼續載入其他設定。請將 `type primary` 改為 `type master` |
| `allow-update`、`allow-notify`、`blackhole` | WARN | 跳過並記錄為不強制 |
| **view 範圍**的 `allow-query` / `allow-recursion` / `allow-transfer` | WARN | 跳過並記錄為不強制；同樣指令在 `zone` 區塊內則靜默跳過 —— 兩種範圍皆不強制（見[存取控制模型](../migration.md#存取控制模型差異)） |
| `controls`、`key`、`server`、`statistics-channels`、`trusted-keys` | WARN | 跳過並記錄為無效（ShadowDNS 未實作這些控制平面／安全功能） |
| 頂層或 view 範圍的 `dnssec-enable` | Silent | 略過，不發出警告 |
| 頂層或 view 範圍的 `recursion`、`forwarders`、`dnssec-validation` | INFO | 跳過；ShadowDNS 為純權威 |
| `rate-limit` 於 view 內 | WARN | 跳過；RRL 只支援 `options` 範圍 |
| `qps-scale` | WARN | 跳過；不實作 load-adaptive scaling |
| 括號不對稱／缺 `;`／未封閉區塊 | fail-closed | 中止啟動並指出檔案與行號 |
| `geoip asnum` 無前綴 `AS<數字>` | fail-closed | 中止啟動 |
| 非 2 字母 ISO 3166-1 的 `geoip country` 碼 | fail-closed | 中止啟動 |
| view 區塊與頂層 zone 混用 | fail-closed | 中止啟動並指出第一個頂層 zone |

Recursion 永遠關閉（`recursion no` 恆為有效），ShadowDNS 是純權威伺服器。**options 範圍的 `allow-transfer` 是 ShadowDNS 唯一會強制的存取控制指令** —— 它就是 AXFR ACL（見[從 BIND 遷移](../migration.md#存取控制模型差異)）。

## 範例

在 Debian/Ubuntu 上，設定會拆成 include 結構。最上層的 `named.conf` 只負責串接各部分：

```text
// named.conf
include "named.conf.options";
include "named.conf.local";
```

`named.conf.options` 放全域的 `options` 區塊。`logging` 寫在 include 檔案中會被忽略，請留在 `named.conf`：

```text
// named.conf.options
options {
    directory           "/etc/bind";
    geoip-directory     "/usr/local/share/GeoIP/";
    listen-on           { any; };
    listen-on-v6        { none; };
    recursion           no;
    minimal-responses   yes;
    version             none;
    hostname            none;
    allow-transfer      { 192.0.2.10; 192.0.2.11; };
};
```

`named.conf.local` 放 `view` 區塊與其 zone。跨 view 同名的 split-horizon zone 採 `db.<zone>-<view>` 連字號命名慣例，讓每個 view 的副本各有獨立檔案：

```text
// named.conf.local
view "th" {
    match-clients { geoip country TH; };
    zone "example.com" {
        type master;
        file "db.example.com-th";
    };
};

view "other" {
    match-clients { any; };
    zone "example.com" {
        type master;
        file "db.example.com-other";
    };
};
```

此處的 `directory "/etc/bind"` 為 Debian 慣用（權威 zone 檔放設定同層）。只存在於單一 view 的 zone 不需 view 後綴 —— 使用純 `db.<zone>`，例如 `db.include-test.example`。

## Zone file 格式

Zone file 採 RFC 1035 master file 格式（`$TTL`、`$ORIGIN`、`@`、跨行 `(...)`、`;` 註解），並支援 `$INCLUDE` / `$include` 指令（裸路徑與 BIND 式雙引號路徑皆可，指令名稱不分大小寫），被引入的片段內也適用。限制：路徑本身**不可包含空白**，加引號也無法繞過。以下名稱要換個寫法，否則區域會載入失敗：

- `$ORIGIN` 或 `$INCLUDE` 的 origin 剛好也是 class 或記錄型別名稱，例如 `$ORIGIN in`：請寫絕對名稱 `$ORIGIN in.example.com.`。
- 標籤以跳脫的點結尾，例如 `foo\.`：不支援。
- 單一標籤用了大量 `\DDD` 跳脫，使文字超過 63 個字元：請改用一般字元，或較短的跳脫，例如空白寫成 `\ `。

其他載入規則：

- Root zone 需要 SOA 記錄，且應位於 apex。完全沒有 SOA 記錄時啟動失敗；若發生在 reload，則該次 reload 失敗並保留先前狀態。
- 不屬於該 zone 的記錄會被跳過，並記錄警告 `ignoring out-of-zone data`；其餘記錄照常服務。
- 否定回應（NXDOMAIN 或 NODATA）的 TTL，取 SOA 記錄的 TTL 與其 minimum 欄位中較小者。
