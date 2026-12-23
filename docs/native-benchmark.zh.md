# 原生效能基準

原生效能基準會在你的電腦上啟動 ShadowDNS 執行檔，送出合成的 DNS 查詢，再產生報告。它可以回答這類問題：「這個版本啟動要多久？」、「在這台機器上，實測每秒能回答多少查詢？」、「重新載入時流量會受什麼影響？」

測試不需要私有資料、容器或 root 權限。所有流量都走本機 loopback 介面，資料由固定的種子產生。

| 你想做的事 | 使用 |
|---|---|
| 確認設定能載入，不提供服務 | [啟動效能基準測試](benchmark.md)（`--dry-run`） |
| 測量單一版本 | 本頁 |
| 判斷某項變更是否讓 ShadowDNS 變慢 | [Perf-Guard](perf-guard.md) |

!!! warning "結果只代表這台機器與這份合成負載"
    壓測端與 ShadowDNS 共用 CPU 和記憶體，流量也不經過實體網路。請勿把結果當成生產環境的容量。

## 開始之前

- 使用 amd64 或 arm64 的 Linux 或 macOS。
- 安裝 `go.mod` 要求的 Go 版本及 `make`。建置修正版壓測工具還需要 Bash 與 `patch`。
- 在 repository 根目錄執行指令。第一次執行會下載 Go 模組，需要網路連線。
- 關閉其他耗資源的程式，一次只跑一項測試。

## 快速開始

以預設的 Small 資料集測量啟動：

```bash
make benchmark
```

接著試跑一次短時間的負載測試：

```bash
make benchmark SUITE=throughput PROFILE=tiny
```

`make benchmark` 會建置 ShadowDNS 與測試程式；負載測試還會建置壓測工具，也就是加上小幅[收尾修正](#負載如何結束)的 dnspyre v3.12.0。完成後會印出結果目錄：

```text
Benchmark results: benchmark-results/throughput-1234567890
```

用瀏覽器開啟該目錄的 `report.html` 即可查看報告。報告只有一個檔案，離線也能開啟。

## 選擇測試項目

用 `SUITE=`（Make）或 `--suite`（CLI）指定測試項目。

| 項目 | 回答的問題 | 預設負載 |
|---|---|---|
| `startup`（預設） | 多久才能給出第一個正確答案？啟動時用多少記憶體？ | 無 |
| `throughput` | 能回答多少查詢？速度多快？ | `direct`、不限速率、10 秒 |
| `capacity` | 實測符合門檻的最高速率是多少？ | `mixed`、從 1,000 QPS 開始、每階段 30 秒 |
| `reload` | 以 SIGHUP 重新載入時，流量會受什麼影響？ | `mixed`、1,000 QPS、10 秒 |
| `soak` | 長時間執行時，記憶體、GC 與 goroutine 如何變化？ | `mixed`、100 QPS、1 小時 |
| `all` | 以上全部，但不含 `soak` | 各項目自己的預設值 |

所有負載測試預設使用 UDP、16 個 worker，並先單獨暖機 1 秒。暖機期間也會檢查有沒有錯誤答案，但不計入測量結果。

`all` 依序執行 `startup`、`throughput`、`capacity`，再以 0%、1%、100% 的檔案變更比例各跑一次 `reload`。有三點需要注意：

- 每次測量都會重新產生資料集並啟動新的伺服器，`capacity` 的每個階段也一樣。
- `DURATION`、`RATE` 等選項會套用到所有負載測試。Profile 有多個視圖時不能指定 `SCENARIO=direct`，因為此時 `reload` 必須使用 `mixed`。
- 遇到第一個無效的測量就會停止，並在報告中保留已完成的部分。若是其他失敗，例如伺服器無法啟動，則完全不會產生報告。

## 選擇資料集

### Profile

Profile 決定資料規模。紀錄數是所有 zone 與所有視圖（view）的合計。

| Profile | Zone 數 | 視圖數 | 邏輯紀錄數 | `alias` 模式的來源紀錄數 |
|---|---:|---:|---:|---:|
| `tiny` | 10 | 1 | 10,000 | 3,607 |
| `small`（預設） | 100 | 3 | 300,000 | 40,011 |
| `medium` | 1,000 | 5 | 5,000,000 | 666,850 |
| `large` | 5,000 | 7 | 42,000,000 | 5,595,450 |
| `xlarge` | 10,000 | 7 | 84,000,000 | 11,190,900 |

- **邏輯紀錄**是伺服器能回答的紀錄，包括 backup zone 從 root zone 取得的部分。
- **來源紀錄**是實際寫在 zone 檔裡的紀錄。

這兩個數字都無法推算記憶體用量，請看實測的 RSS。測試不會先檢查可用的記憶體或磁碟空間，也不會自動改用較小的 Profile，因此請從 `small` 開始逐步加大。

### 模式

| 模式 | Zone 檔內容 |
|---|---|
| `alias`（預設） | Backup zone 只含自己的 TXT 紀錄，其餘取自 root zone。請參閱 [Zone Aliasing 原理](guides/zone-aliasing.md)。 |
| `standalone` | 每個 zone 都含有完整紀錄，來源紀錄數等於邏輯紀錄數。 |

兩種模式對相同查詢會給出相同答案。在 `standalone` 模式下，manifest 會把所有 zone 都算成 root。

### 種子

`SEED` 預設為 42。產生器版本相同時，相同的 Profile、模式與種子會產生相同的檔案和 `content_sha256`。

## 產生資料集供檢視

執行測試不需要這個步驟。`run` 每次都會自行產生暫時的資料集，也無法指定現有的資料集。想查看輸入內容或自行載入時，才需要另外產生：

```bash
make benchmark-generate PROFILE=tiny
```

預設輸出目錄是 `benchmark-results/<profile>-<mode>-<seed>`，可用 `OUTPUT=` 變更。目錄必須不存在或是空的。

| 路徑 | 內容 |
|---|---|
| `named.conf`、`shadowdns.yaml` | 伺服器設定 |
| `zones/` | 每個視圖的每個 zone 各一個檔案 |
| `geoip/` | 合成的國家與 ASN 資料庫 |
| `queries/` | 每種情境各一份查詢名稱清單 |
| `manifest.json` | Profile、模式、種子、視圖、紀錄數與內容雜湊值 |

網域名稱使用 `example.test`，IP 位址取自文件專用範圍。設定檔使用相對路徑，因此要在該目錄內啟動 ShadowDNS：

```bash
make build
cd benchmark-results/tiny-alias-42
"../../bin/shadowdns-$(go env GOOS)-$(go env GOARCH)" \
    --named-conf named.conf --config shadowdns.yaml --dry-run
```

磁碟用量可參考一台 macOS 主機的實測值：Small `alias` 約 3 MB、Small `standalone` 約 12 MB、Medium `alias` 約 49 MB。Large 與 XLarge 未實測。

`generate` 中斷或失敗時，可能留下不完整的目錄。重試前請先刪除。

## 選擇查詢內容

### 情境

| `SCENARIO` | 查詢類型 | 預期答案 |
|---|---|---|
| `direct` | A | 一筆 A 紀錄 |
| `cname` | A | 一層 CNAME，再到 A 紀錄 |
| `multi` | A | 兩或三層 CNAME，再到 A 紀錄 |
| `nxdomain` | A | NXDOMAIN |
| `nodata` | A | NOERROR，但沒有答案 |
| `wildcard` | A | 由萬用字元產生的 A 紀錄 |
| `aaaa`、`txt`、`mx`、`ns`、`soa` | 同名類型 | 該類型的紀錄 |
| `mixed` | A | 下表的組合 |

`mixed` 以固定比例混合六種情境：

| 直接 A | 單層 CNAME | 多層 CNAME | NXDOMAIN | NODATA | 萬用字元 |
|---:|---:|---:|---:|---:|---:|
| 30% | 35% | 15% | 10% | 5% | 5% |

這裡的 NXDOMAIN 與 NODATA 是正確答案，不是錯誤。這些權重是合成模型，並非實際觀察到的流量；選擇原因請見 [ADR 0003](adr/0003-mixed-dns-workload.md)。

每種情境都有 30% 的查詢送往 root zone、70% 送往 backup zone。查詢清單以固定大小的區塊重複，因此測試時間很短時，可能停在區塊中間，使比例略有偏差。

### 分布

| `DISTRIBUTION` | 流量 |
|---|---|
| `hotspot`（`mixed` 的預設值） | 80% 的查詢集中在約 20% 的名稱 |
| `uniform`（其他情境的預設值） | 選中的名稱平均查詢 |

Root 與 backup 名稱的 20% 會分別取整數，因此清單較小時只是近似值。

### ECS 與視圖

`mixed` 會測試每個視圖。它為每個視圖啟動一個 dnspyre 程序，各自送出能選中該視圖的 [ECS](guides/ecs.md) 前綴。`CONCURRENCY` 與 `RATE` 是這些程序共用的總量，所以都不能小於視圖數（`RATE=0` 表示不限速率，也可以使用）。

其他情境不送 ECS，只用一個程序。查詢只會到達最後一個視圖，也就是接受任何來源的視圖。

負載測試會自動設定 ECS。CLI 的 `--ecs` 只對 `startup` 有用，可檢查每個視圖的答案。Make 沒有對應的變數。

### 傳輸協定

預設使用 UDP。設定 `TRANSPORT=tcp` 可改用 TCP，負載前後的答案檢查也會跟著使用 TCP。測試不涵蓋 DNS-over-HTTPS。

## 執行負載測試

### 負載如何結束

測試時間結束時，壓測工具會停止送出查詢，並等待尚未完成的查詢。每筆查詢的 5 秒逾時從請求開始算起，不會在測試時間結束時重新計時。

- 及時收到的回應視為正常回應，完整的等待時間也會計入延遲。
- 逾時或發生其他網路錯誤的查詢仍算 I/O 錯誤，錯誤答案也仍是錯誤答案。
- 等待時間會計入計算速率用的經過時間。因此，接近結束時只要遺失一筆回應，就可能讓測試延長最多約 5 秒，並拉低 QPS。
- 按下 Ctrl-C 或以其他方式中斷時，負載會立即停止，不會等待。

原版 dnspyre v3.12.0 則會在時間到時切斷尚未完成的查詢，並計為 I/O 錯誤，每個 worker 最多一筆。這項修正只排除這類人為造成的錯誤，不能避免封包遺失，也不改變任何門檻。

### Throughput：吞吐量

```bash
# 以 16 個 worker 全速查詢
make benchmark SUITE=throughput

# 測試所有視圖，總速率固定為 5,000 QPS，持續一分鐘
make benchmark SUITE=throughput SCENARIO=mixed RATE=5000 DURATION=60s
```

指定速率時，報告會顯示是否達到目標：

| `delivery` | 意義 |
|---|---|
| `unlimited` | 沒有設定目標 |
| `target_reached` | 伺服器收到的速率達到目標 |
| `below_target` | 伺服器收到的速率低於目標 |
| `unverified` | 計數缺漏或互相矛盾 |

所有速率的分母，都是從啟動壓測端到最後一個壓測端結束的時間，包含程序啟動、等待最後回應與寫出報告的時間。因此測試時間越短，算出的速率就越會低於伺服器實際承受的速率，出現 `below_target` 也很常見。拉長 `DURATION` 可以減少影響。

### Capacity：容量

```bash
make benchmark SUITE=capacity RATE=1000 MAX_RATE=50000
```

測試從 `RATE` 開始，每次加倍，直到某個階段未通過或到達 `MAX_RATE`（預設 100,000）。接著最多再用五個階段縮小範圍。使用預設值時最多 13 個階段，負載時間約 7 分鐘，另加準備時間。若只想測單一速率，請把 `RATE` 設成與 `MAX_RATE` 相同。

一個階段必須符合所有條件才算通過：

- 伺服器收到的速率至少達到目標的 98%；
- 用戶端 P99 延遲不超過 20 ms；
- 發生 I/O 錯誤的查詢不超過 0.1%（查詢少於 1,000 筆時，只要一個錯誤就不通過）；
- 沒有錯誤或非預期的答案。

`lower_bound_qps` 是通過的階段中，成功回應速率的最高值。它是已證實的下限，**不是伺服器的極限**。

| 階段狀態 | 意義 |
|---|---|
| `PASS` | 符合所有門檻 |
| `FAIL` | 負載有送達，但延遲或 I/O 錯誤過高 |
| `INCONCLUSIVE` | 負載未送達，或無法驗證 |
| `INVALID` | 答案錯誤或計數互相矛盾，測試會停止 |

只要有任何階段是 `INCONCLUSIVE`，或沒有任何階段通過，整體結果就是 `INCONCLUSIVE`。常見原因是壓測端比伺服器更早用完 CPU。若已找到下限，報告仍會列出。

若在階段結束前遺失回應，等待逾時也可能讓送達率降到 98% 以下。即使 I/O 錯誤率未超過 0.1%，該階段仍會判為 `INCONCLUSIVE`。拉長 `DURATION` 可降低這段等待時間的影響。

### Reload：重新載入

```bash
make benchmark SUITE=reload CHANGE_PERCENT=1
```

`CHANGE_PERCENT` 必填，只能是 0、1 或 100。測試程式會在該比例的 zone 檔中各加入一筆 TXT 紀錄，在負載期間送出 SIGHUP，之後再查詢伺服器，確認哪些檔案已變更。檔案數會無條件進位：Tiny 只有 10 個檔案，1% 會變更 1 個，實際是 10%。報告會同時列出要求與實際的比例。

測試程式以很短的觀察窗查看伺服器計數：

| 報告欄位 | 涵蓋範圍 |
|---|---|
| Baseline | 送出訊號前，穩定負載下約 100 ms 的觀察窗 |
| Signal to observation | 從送出 SIGHUP，到查詢指標時第一次看到重新載入完成。其中包含兩次查詢之間的延遲（約 20 ms 加上查詢本身的時間），因此不是精確的重新載入時間。 |
| Post-signal, pre-success traffic | 訊號送出後、看到成功之前，兩次指標查詢之間的流量 |
| Overlapping window | 從訊號送出後第一次查詢指標，到看到成功為止，每個至少 100 ms 的觀察窗 |
| After | 成功後第一個完整的觀察窗 |
| Max QPS drop | 各個 Overlapping window 與 Baseline 相比的最大降幅。速率低時，多或少幾筆查詢就會明顯影響數值。 |

`continuous` 只有兩種值：

- `true`：重新載入尚未完成時，已觀察到請求與回應，而且用戶端沒有 I/O 錯誤。這不能證明每一筆查詢都沒受影響。
- `null`（報告顯示為 —）：證據不足。這**不代表**服務曾經中斷。

變更量小時，重新載入常常快到來不及查詢兩次指標。此時原因會是 `insufficient_traffic_evidence_before_reload_success`，報告狀態為 `INCONCLUSIVE`。`all` 也包含這類小型重新載入，所以同樣常出現 `INCONCLUSIVE`。

請至少使用 `RATE=100` 與 `DURATION=1s`，較大的 Profile 需要更長時間。如果負載在最後一個觀察窗之前就結束，結果會是 `INVALID`，原因為 `load_ended_before_reload_coverage`。用戶端發生 I/O 錯誤時，重新載入測試也會是 `INVALID`。

使用 `mixed` 時，事後會檢查每個視圖的每個檔案。只有單一視圖的 Tiny 可以使用不含 ECS 的情境。

重新載入會更新哪些內容，請見[重新載入 ShadowDNS](operations/reloading.md)。

### Soak：長時間測試

```bash
# 先試跑一小段時間
make benchmark SUITE=soak DURATION=10m

# 預設執行一小時
make benchmark SUITE=soak RATE=500
```

Soak 固定使用 `mixed`，速率必須大於 0。它會在開始時、每 5 秒，以及結束時對伺服器取樣。

- 報告保留第一筆與最後一筆樣本，加上最多 4,096 筆定期樣本。約 5 小時 41 分鐘以內的測試會保留全部樣本；更長的測試則每 N 筆保留一筆，N 記錄在 `retain_every_n_ticks`。`sample_count` 仍會計算所有樣本。
- `endpoint_change` 是最後一筆減去第一筆的差值。只看到 RSS 增加，不能證明有記憶體洩漏。請查看完整曲線，並對照 heap 與 goroutine 數量。
- 負載期間的 RSS 峰值只採用完全落在負載期間、且有保留的樣本。測試不到 5 秒時沒有這種樣本，因此值為 `null`。

## 每次測試都會檢查什麼

每次測試都依照相同順序進行：

1. 產生暫時的資料集，並在 loopback 上以 1024 以上的可用連接埠啟動 ShadowDNS。
2. 持續送出 DNS 查詢，直到取得第一個正確答案。這段時間就是啟動時間，上限為 5 分鐘。
3. 抽查答案（preflight），再閒置一秒。
4. 若是負載測試，先暖機再施加負載。
5. 再次抽查相同的答案（postflight）。
6. 停止伺服器並刪除暫存檔。

抽查會對一個 root zone 與一個 backup zone 各送出 11 種查詢，對象是最後一個視圖；啟用 ECS 時則再加上每個視圖。抽查會比對完整答案。

負載期間只比對總數，包括回應碼、錯誤數與各視圖的查詢數。這樣能降低測量成本，但**無法證明每一筆答案都正確**。

伺服器的 `GOMAXPROCS` 會設為可用 CPU 數的一半，至少為 1。這會限制 Go 的平行度，但不會保留專用的 CPU 核心。`run` 指令沒有變更此值的選項，報告會記錄實際數值。測試會開啟指標；查詢日誌、速率限制、CNAME 收合與 `pprof` 都是關閉的，壓測端也不會送出 DNS Cookie。若變更涉及這些功能，需要另外測試。

## 閱讀報告

### 狀態與結束代碼

| 狀態 | 意義 | CLI 結束代碼 |
|---|---|---|
| `COMPLETE` | 測試已完成，但這不是效能好壞的判定 | 0 |
| `INCONCLUSIVE` | 測試已完成，但證據不足以下結論 | 0 |
| `INVALID` | 答案錯誤、計數互相矛盾或觀察範圍不足，請勿使用這些數值 | 1 |

腳本若需要明確結論，必須讀取 `status`，不能只看結束代碼。其他失敗的結束代碼也是 1，而且通常不會產生報告。透過 Make 執行時，任何失敗都會變成 Make 自己的非零代碼。

少量 I/O 錯誤不會讓 `throughput` 或 `soak` 變成 `INVALID`。使用結果前，請先查看錯誤數。

若測量完成前就出現錯誤答案，報告會列出 `failed_suite`、原因與重現所需的輸入，但不會有該步驟的測量值。

### 速率與延遲

報告中的時間以奈秒（ns）表示，1 ms 等於 1,000,000 ns；記憶體以位元組表示。

| 欄位 | 意義 |
|---|---|
| Target QPS | 你要求的速率 |
| Attempted QPS | dnspyre 記錄的查詢速率，包含最後發生 I/O 錯誤的查詢 |
| Server received QPS | 伺服器統計到的請求速率 |
| Completed QPS | 用戶端收到相符回應的速率，包含預期的否定答案 |
| Sent QPS（capacity） | 永遠無法取得：dnspyre 無法確認實際送出多少封包 |
| Client P50、P95、P99 | 用戶端等待回應的時間，不含 I/O 錯誤 |
| 伺服器延遲（JSON） | ShadowDNS 內部的處理時間，不能與用戶端延遲直接比較 |

有多個壓測端時，會先合併各自的延遲計數，再計算百分位數，不會直接平均百分位數。

### 記憶體、CPU 與 GC

| 欄位 | 測量方式 |
|---|---|
| 啟動、抽查、負載期間的 RSS 峰值 | 該階段**樣本**中的最大值。取樣間隔目標是 10 ms，soak 負載期間則是 5 秒。 |
| 閒置 RSS | 閒置那一秒內的最後一筆樣本 |
| CPU cores | CPU 時間除以經過時間；1.5 表示平均使用一個半核心 |
| GC count、GC pause | **伺服器啟動以來的累計值**，不是單一階段的數值 |
| 壓測端 RSS 峰值（JSON） | 作業系統為每個 dnspyre 程序記錄的峰值 |

判讀時請注意：

- **取樣峰值可能漏掉短暫的高點。** Linux 直接讀取 `/proc`；macOS 每次取樣都要執行 `ps`，實際間隔會更長。請勿比較兩種系統之間的微小差異。
- **GC 次數要自行相減。** 想知道某個階段的 GC 次數，請減去前一階段的數值。Soak 的 `endpoint_change` 已經算好差值。
- **「Checks peak」不是負載期間的峰值。** 它只涵蓋抽查答案的期間。
- **請勿加總各壓測端的峰值。** 各程序不一定在同一時間達到峰值。

### 無法取得的值

無法取得的值，在 `result.json` 中是 `null`，在 HTML 報告中顯示為 `—`，絕不代表 0。常見原因包括平台不提供該指標、階段太短來不及取樣，或步驟沒有完成。

### 壓測端的記憶體用量

dnspyre 在結束前，會把每一筆回應的時間紀錄留在記憶體中，即使報告只用到統計結果也一樣。因此它的記憶體用量會隨著**速率 × 時間**增加。

在 64 位元系統上，每筆紀錄占 32 位元組，dnspyre 產生報告時還會再複製一份。因此每筆回應至少需要約 64 位元組，尚未計入其他用量：

| 負載 | 回應數 | 時間紀錄的最低用量 |
|---|---:|---:|
| 100 QPS，1 小時 | 360,000 | 23 MB |
| 100,000 QPS，60 秒 | 6,000,000 | 384 MB |
| 10,000 QPS，1 小時 | 36,000,000 | 2.3 GB |

執行長時間或高速率的測試前，請先預留記憶體。壓測端的記憶體增加，不能當成伺服器洩漏的證據，但可能拖慢整台機器。

dnspyre 的原始報告會在每次測量後刪除。結果目錄只保留統計結果；soak 另外保留選取的樣本。

### 確認測的是哪個版本

報告會用多個欄位識別每個程式。需要精確確認時，請以 SHA-256 為準：

| 欄位 | 來源與限制 |
|---|---|
| SHA-256 | 你指定的檔案。若指定的是包裝腳本，雜湊值就是該腳本的。 |
| 伺服器版本 | 由執行中的伺服器回報。本機建置都顯示 `dev`，不同的建置可能看起來一樣。 |
| Go 版本 | 由執行中的伺服器回報；無法取得時改從檔案讀取 |
| Revision | 內嵌在檔案中的 Git commit。它**不會**顯示當時是否有未提交的變更。 |
| dnspyre 版本 | 報告依檔案的模組資訊辨識出的建置版本：含收尾修正的版本為 `v3.12.0+shadowdns.drain1`，原版為 `v3.12.0` |

版本資訊缺漏、格式無法辨識，或在測試期間改變時，值會是 `null`。

請勿直接比較這兩種 dnspyre 版本測得的結果。它們計算測試收尾的方式不同，會影響 I/O 錯誤、QPS 與延遲。請改用同一個 dnspyre 檔案重新測量舊版 ShadowDNS；SHA-256 相同即可確認是同一個檔案。

!!! warning "測試期間請勿替換程式"
    `run` 在開始時計算雜湊值，之後直接使用原位置的檔案。若在執行期間重新建置伺服器或變更符號連結，雜湊值可能與實際測量的程式不符。

## 結果與暫存檔

### 結果目錄

沒有指定 `OUTPUT` 時，每次都會在目前目錄下建立新的 `benchmark-results/<suite>-<隨機數字>`。舊結果不會自動刪除；repository 根目錄的 `benchmark-results/` 已設定為 Git 忽略。

| 檔案 | 用途 |
|---|---|
| `result.json` | 所有記錄值，供腳本使用或封存 |
| `report.html` | 以表格與圖表呈現相同資料，所需內容全部內嵌 |

兩個檔案都只有你自己能讀取。報告不含主機名稱、使用者名稱與本機路徑，但包含作業系統、CPU 數、雜湊值與時間。伺服器日誌會輸出到終端機，不會寫入報告，其中可能有本機路徑，分享前請先檢查。

!!! warning "每次都使用新的輸出目錄"
    既有結果絕不會被覆寫，但 `run` 在測量**結束後**才檢查。若目錄中已有 `result.json` 或 `report.html`，整次測試的結果都會遺失。

### 硬連結

每個檔案會先以暫時名稱寫入，再用硬連結建立正式名稱，避免把不完整的檔案誤認為已完成。因此輸出目錄所在的檔案系統必須支援硬連結。FAT、exFAT 與部分網路磁碟不支援，測試最後會出現 `cannot publish result.json`。使用新位置前，請先用 Tiny 跑一次 startup 測試。

如果只有 HTML 報告產生失敗，`result.json` 仍會保留。

### TMPDIR

暫時的資料集與壓測端報告會放在 `TMPDIR`；未設定時使用 `/tmp`。部分 Linux 系統的 `/tmp` 位於記憶體中，放入大型資料集也會占用記憶體。若要改用其他磁碟，請先建立目錄，再指定絕對路徑：

```bash
mkdir -p /var/tmp/shadowdns-benchmark
TMPDIR=/var/tmp/shadowdns-benchmark make benchmark PROFILE=medium
```

Ctrl-C、SIGTERM 與 SIGHUP 會停止伺服器與壓測端，並刪除暫存檔。中斷的測試通常不會留下報告，除非中斷前已確認有錯誤答案。

SIGKILL 或斷電時無法清理。確認沒有測試在執行後，可以刪除 `TMPDIR` 中殘留的 `shadowdns-benchmark-*` 與 `shadowdns-load-*` 目錄，以及輸出目錄中的 `.result.json-*` 或 `.report.html-*` 檔案。

### 極長的路徑

請使用較短的輸出路徑。程式會先解析符號連結，所以看似很短的連結，實際路徑可能已接近作業系統的長度上限。此時 `generate` 可能在寫入部分檔案後，才出現 `file name too long`。請刪除不完整的目錄，改用實際路徑較短的位置。

## 直接使用 CLI

要測量現有的執行檔，或需要使用 `--ecs` 時，請直接使用 CLI。

!!! danger "請勿用 `BINARY=` 把自己的執行檔傳給 `make benchmark`"
    `make benchmark` 一定會先建置，並把新的執行檔寫到 `BINARY`，這會**覆寫你的檔案**。請改用下方的 `--binary`。

先建置工具，只需執行一次：

```bash
mkdir -p bin
go -C test/benchmark build -o "$PWD/bin/benchmark" .
make benchmark-dnspyre
```

`make benchmark-dnspyre` 會把含收尾修正的壓測工具寫到 `bin/dnspyre`。

接著執行測試：

```bash
# 測量啟動，並檢查每個視圖
bin/benchmark run --binary ./shadowdns-candidate --ecs

# 以 TCP 執行 mixed 負載
bin/benchmark run --binary ./shadowdns-candidate --dnspyre bin/dnspyre \
    --suite throughput --scenario mixed --transport tcp --duration 30s
```

`run` 的選項：

| Make 變數 | CLI 旗標 | 預設值 | 說明 |
|---|---|---|---|
| — | `--binary` | 必填 | ShadowDNS 執行檔 |
| `SUITE` | `--suite` | `startup` | |
| `PROFILE` | `--profile` | `small` | |
| `MODE` | `--mode` | `alias` | |
| `SEED` | `--seed` | `42` | |
| `OUTPUT` | `--output` | 新目錄 | |
| — | `--ecs` | 關閉 | 用於 `startup` |
| `DNSPYRE` | `--dnspyre` | 由 Make 建置 | dnspyre 檔案的路徑，會直接使用該檔案。用 CLI 執行負載測試時必填。也可使用原版 v3.12.0，但[負載的結束方式不同](#負載如何結束) |
| `SCENARIO` | `--scenario` | 依測試項目 | |
| `DISTRIBUTION` | `--distribution` | 依情境 | |
| `TRANSPORT` | `--transport` | `udp` | |
| `CONCURRENCY` | `--concurrency` | `16` | Worker 總數 |
| `RATE` | `--rate` | 依測試項目 | 總 QPS；在允許的項目中，0 表示不限速率 |
| `DURATION` | `--duration` | 依測試項目 | 例如 `30s`、`10m` 或 `1h` |
| `WARMUP` | `--warmup` | `1s` | 0 表示不暖機 |
| `MAX_RATE` | `--max-rate` | `100000` | 只用於 `capacity` 與 `all` |
| `CHANGE_PERCENT` | `--change-percent` | 無 | `reload` 必填；`all` 不可使用 |

使用 `SUITE=startup` 時，Make 會忽略負載相關的變數，CLI 則會拒絕對應的旗標。`bin/benchmark generate` 只接受 `--profile`、`--mode`、`--seed`，以及必填的 `--output`。完整旗標清單可執行 `bin/benchmark run --help` 查看；`compare` 指令請見 [Perf-Guard](perf-guard.md)。

## 疑難排解

| 訊息或結果 | 處理方式 |
|---|---|
| `output directory is not empty` | 為 `generate` 指定新目錄，或刪除舊目錄 |
| `result.json: file already exists` | 指定新的 `OUTPUT` 目錄後重跑 |
| `cannot publish result.json` | 檢查輸出目錄的可用空間，以及是否支援硬連結 |
| `--change-percent must be 0, 1 or 100` | 在 `reload` 指令加上 `CHANGE_PERCENT=` |
| `--concurrency and nonzero --rate must each be at least N` | 把 `CONCURRENCY` 或 `RATE` 提高到至少等於視圖數 |
| `multi-view reload requires --scenario mixed` | 移除 `SCENARIO`，或改用 Tiny |
| `waiting for first correct DNS answer` | 查看訊息上方的伺服器日誌，或改用較小的 Profile |
| Delivery 為 `below_target` | 拉長 `DURATION`、降低 `RATE` 或增加 worker |
| Capacity 為 `INCONCLUSIVE` | 查看各階段的原因並關閉其他程式；已列出的下限只能當下限使用 |
| Reload 的 Continuous 為 — | 提高 `RATE` 或改用較大的 Profile；重新載入太快時，仍可能觀察不到 |

## 背景資料

- [ADR 0001：如何比較效能測試結果](adr/0001-benchmark-comparability.md)
- [ADR 0003：為什麼 mixed 負載混合不同解析情境](adr/0003-mixed-dns-workload.md)
- [監控](operations/monitoring.md)：測試程式使用的伺服器指標
