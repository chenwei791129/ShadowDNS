# Perf-Guard：比較兩個版本的效能

Perf-Guard 會在你的電腦上分別測量基準版本與候選版本的 ShadowDNS，判斷候選版本的 UDP
查詢效能是否退步。測試時，兩邊使用相同的合成 DNS 資料與查詢清單，但實際送出的查詢筆數與抵達順序可能不同。

如果只要測量單一版本，或要測試容量上限、重新載入與長時間運作，請參閱
[原生效能基準](native-benchmark.md)。設計理由記錄於
[ADR 0001](adr/0001-benchmark-comparability.md)。

## 快速開始

在 Linux 或 macOS（amd64 或 arm64）的 repository 根目錄執行。需要 Go、Git、Bash 與 Make，
建置修正版壓測工具還需要 `patch`。第一次執行時可能還會下載 Go 模組。

```bash
make perf-guard
```

這個指令使用 `standard` 預設組合，比較最後一次 commit（`HEAD`）與目前的工作目錄，包含尚未提交的修改。
結束時會顯示判定結果與報告目錄：

```text
Comparison: PASS
Benchmark results: benchmark-results/compare-1234567890
```

用瀏覽器開啟該目錄中的 `report.html` 即可查看報告，不需要網路連線。

!!! warning "分支上已有 commit 時，請指定 BASE"
    預設的基準版本是 `HEAD`，不是 `main`，因此只會測量尚未提交的修改。已提交的內容兩邊都有，
    如果工作目錄沒有其他修改，比較的就是同一個版本。要測量整個分支的影響，請以分支起點作為基準：

    ```bash
    make perf-guard BASE="$(git merge-base origin/main HEAD)"
    ```

## 何時需要執行

修改下列任一範圍時，請在送審前執行 `standard`：

| 修改範圍 | 例子 |
|---|---|
| 查詢熱路徑 | View 比對、zone 查找、別名改寫、CNAME 鏈、ECS、組合回應、每筆查詢都會更新的指標 |
| DNS 與熱路徑函式庫 | `codeberg.org/miekg/dns`、GeoIP 查詢或雜湊函式庫 |
| Go runtime | Go 版本、垃圾回收設定、`GOMAXPROCS` 的處理方式 |
| 載入與重新載入 | 解析 zone、載入設定、記憶體中的資料結構、切換執行狀態 |

只修改文件、打包或測試時不需要執行。

Perf-Guard 無法涵蓋上表的所有情況：

- 它會測量啟動時間，但不會觸發重新載入。修改重新載入相關程式時，請另外用
  [原生效能基準](native-benchmark.md)的 Reload 測試分別測量兩個版本。
- 它只傳送 UDP 查詢，不測量 TCP 或 DNS-over-HTTPS。
- 合成設定未啟用查詢速率限制、查詢記錄、CNAME 鏈收合或 Ephemeral API，查詢也不帶 DNS Cookie。若改動只影響這些功能，請另外測試。

## 選擇要比較的版本

`BASE` 與 `CANDIDATE` 都可以指定 Git commit、分支或標籤，也可以指定 `WORKTREE`，代表目前的工作目錄。

| 目的 | 指令 |
|---|---|
| 比較尚未提交的修改與最後一次 commit | `make perf-guard` |
| 比較工作目錄與分支起點 | `make perf-guard BASE="$(git merge-base origin/main HEAD)"` |
| 比較兩個 commit、分支或標籤 | `make perf-guard BASE=main CANDIDATE=my-branch` |
| 比較同一個版本（A/A 校準） | `make perf-guard BASE=HEAD CANDIDATE=HEAD` |

指定 Git 版本時，程式碼會匯出到暫存目錄再建置，不會切換或重設你的 checkout。
`WORKTREE` 則直接在原處建置，因此建置完成前請勿修改原始碼。

兩個版本都使用目前 checkout 中的測試程式與壓測工具。太舊的版本可能缺少測試所需的 flag 或指標，因而無法完成測試。

報告會記錄各執行檔的 SHA-256，但不會記錄對應的 Git 版本。分享結果時，請一併附上兩個 commit ID。

### 比較不同的 Go 版本

建置每個版本時，Go 會依照一般的工具鏈選擇規則，參考該版本的 `go.mod` 決定使用哪個 Go 版本。
如果你安裝的 Go 比兩邊 `go.mod` 指定的版本都新，兩邊可能都會用你安裝的版本建置，也就比較不出 Go runtime 的差異。
請查看報告中 **Tools & builds** 的 Go 欄位。如果版本不符預期，請自行建置兩個執行檔，再[直接比較](#比較兩個執行檔)。

### 比較兩個執行檔

若要比較自行建置的執行檔，請先[建置效能測試工具](native-benchmark.md#直接使用-cli)，再直接執行 `benchmark compare`：

```bash
./bin/benchmark compare \
    --baseline ./shadowdns-old \
    --candidate ./shadowdns-new \
    --dnspyre ./bin/dnspyre
```

請用相同的建置參數建置兩個版本，否則測得的差異也會包含建置參數的影響。

## 預設組合與所需時間

| 預設組合 | 資料 | 查詢情境 | 暖機＋測量 | 輪數 | 負載時間 |
|---|---|---|---|---|---|
| `quick` | Small，別名模式 | Mixed | 10 秒＋30 秒 | 1 | 1 分 20 秒 |
| `standard`（預設） | Medium，別名模式 | Direct A、CNAME、Mixed | 30 秒＋60 秒 | 3 | 27 分鐘 |
| `full` | Large，別名與獨立模式 | 全部 12 種 | 30 秒＋180 秒 | 3 | 8 小時 24 分鐘 |

負載時間只包含暖機與測量，不含建置、產生資料、啟動伺服器、等待最後回應與檢查答案。每次測量都會重新產生資料並啟動新的伺服器，
所以 `standard` 要重複 18 次，`full` 則要 144 次。測量會依序進行，不會同時執行。

- 開發過程中可用 `quick` 快速檢查。只測一輪不足以做出正式判定，因此結果為 `INCONCLUSIVE`；如果確認答案錯誤，則為 `FAIL`。
- 正式判定請用 `standard`。
- 只有在確實需要時才用 `full`，例如大幅調整資料結構。Medium 有 500 萬筆邏輯紀錄，Large 則有 4,200 萬筆。
  執行前請先確認記憶體與磁碟空間足夠。

```bash
make perf-guard PRESET=quick
```

### 正式測試前的準備

- 關閉其他耗用資源的程式，也不要同時執行建置、測試或另一個效能測試。
- 使用筆記型電腦時，請接上電源並避免進入睡眠。
- 不要比較不同電腦測得的數字，只有同一次測試中的兩個版本可以互相比較。

### 可調整的選項

透過 Make 執行時，請使用第一欄的變數。第二欄是 `benchmark compare` 對應的 flag。

| 變數 | Flag | 預設值 | 說明 |
|---|---|---|---|
| `BASE` | – | `HEAD` | 基準版本。CLI 改用 `--baseline PATH` |
| `CANDIDATE` | – | `WORKTREE` | 候選版本。CLI 改用 `--candidate PATH` |
| `PRESET` | `--preset` | `standard` | `quick`、`standard` 或 `full` |
| `SEED` | `--seed` | `42` | 產生合成資料的種子 |
| `OUTPUT` | `--output` | `benchmark-results/` 下的新目錄 | 目錄中不可已有 `result.json` 或 `report.html` |
| `SERVER_GOMAXPROCS` | `--gomaxprocs` | 可用 CPU 數的一半，至少為 1 | 只套用於伺服器。使用 Make 時也可設定 `GOMAXPROCS` |
| `DNSPYRE` | `--dnspyre` | 從 `tools/dnspyre` 建置，並加上[收尾修正](native-benchmark.md#負載如何結束) | 其他 dnspyre 檔案的路徑，兩個版本都會使用。直接使用 CLI 時必須指定路徑 |
| `PROFILE` | `--profile` | 依預設組合 | `tiny`、`small`、`medium`、`large` 或 `xlarge` |
| `WARMUP` | `--warmup` | 依預設組合 | 設為 `0` 可停用暖機 |
| `DURATION` | `--duration` | 依預設組合 | 測量時間，例如 `30s` |
| `ROUNDS` | `--rounds` | 依預設組合 | 每個情境的配對輪數 |
| `CONCURRENCY` | `--concurrency` | `16` | 壓測工具的 worker 總數 |
| `RATE` | `--rate` | `0`（不限速） | 限速時結果為 `INCONCLUSIVE`；答案錯誤時則為 `FAIL` |

最後六項只要有任何一項與預設組合不同，就會成為非正式測試，無法得到通過的結果。
調整 `SEED` 或伺服器的 `GOMAXPROCS` 則仍算正式測試。

Make 也會讀取 shell 環境中的同名變數。請先取消不打算使用的變數。

## 如何配對比較

電腦的效能會在測試期間逐漸變化，例如因 CPU 溫度升高而變慢。為了降低影響，Perf-Guard
會接連測量兩個版本，並在每輪交換順序。以下的 A 是基準版本，B 是候選版本：

```text
Round 1:  A  B
Round 2:  B  A
Round 3:  A  B
```

它會先計算**同一輪內**候選版本相對於基準版本的變化，再取各輪變化的中位數，
而不是分別算出兩個版本的中位數再比較。以下用虛構的數字說明：

| 輪次 | 基準版本 QPS | 候選版本 QPS | 變化 |
|---|---|---|---|
| 1 | 1,000 | 980 | −2% |
| 2 | 900 | 846 | −6% |
| 3 | 1,000 | 970 | −3% |

結果取中間的 −3%。變化介於 −6% 與 −2% 之間，因此極差為 4 個百分點。

## 判定結果

每種查詢情境與資料模式的組合各有一個判定。整體結果取其中最嚴重的一個，
由重到輕依序為 `FAIL`、`INCONCLUSIVE`、`WARN`、`PASS`。

| 判定 | 條件 | 處理方式 |
|---|---|---|
| `FAIL` | QPS 中位數降幅超過 5%、P99 延遲中位數增幅超過 15%，或確認答案錯誤 | 修正問題。維護者可以接受已知的效能退步，但報告中的判定仍是 `FAIL` |
| `INCONCLUSIVE` | 測量結果不足以做出判斷 | 不可視為通過，請依下方說明查看原因 |
| `WARN` | 閒置記憶體、負載期間記憶體、CPU 用量或啟動時間的中位數增幅超過 10% | 在 pull request 中說明增加的原因 |
| `PASS` | 沒有上述情況 | 可以繼續 |

剛好等於門檻時不算超過。同一組只要確認有錯誤答案，即使缺少其他測量結果，也一律判為 `FAIL`。
QPS 與延遲門檻則只在該組測量可靠時才適用。因此，如果測量結果不穩定，即使看起來大幅變慢，也會判為
`INCONCLUSIVE`，不會判為 `FAIL`。

各項指標的測量方式如下：

- **QPS**：完成的回應數除以壓測工具的執行時間，其中包含工具啟動、等待最後回應與寫出報告的時間。
- **P99**：由客戶端測得，以合併後的延遲直方圖計算。
- **記憶體**：伺服器的常駐記憶體（RSS），分別取閒置期間的最後一次取樣，以及負載期間的最高取樣值。
- **啟動時間**：從啟動伺服器到第一次取得正確答案的時間。

### 為什麼結果是 INCONCLUSIVE

| 報告中的原因 | 說明 |
|---|---|
| `io_errors` | 該組至少有一筆查詢發生 I/O 錯誤，例如逾時 |
| `qps_range_above_10_pp` | 各輪 QPS 變化的差距超過 10 個百分點 |
| `p99_range_above_30_pp` | 各輪 P99 變化的差距超過 30 個百分點 |
| `not_formal_three_round_comparison` | 使用 `quick`，或更改了預設組合的設定 |
| `limited_or_unverified_load` | 使用 `RATE` 限速 |
| `incomplete_rounds`、`invalid_pair`、`missing_measurement` | 測試提早結束，或有測量失敗 |
| `invalid_measurement` | 一致性檢查未通過，例如客戶端與伺服器的計數不符 |
| 名稱以 `_unavailable` 結尾 | 無法取得必要的指標 |

!!! warning "一筆 I/O 錯誤就會導致無法判定"
    Perf-Guard 不容許任何 I/O 錯誤。壓測工具會以最快速度送出查詢，又和伺服器共用同一台電腦，
    因此即使程式碼沒有問題，也可能遺失回應。在某些電腦上，就算比較的是同一個版本，結果也可能是
    `INCONCLUSIVE`。這不代表效能退步，但也不能視為通過。

測量時間結束時仍在等待回應的查詢，本身不算錯誤。壓測工具會[等待這些查詢](native-benchmark.md#負載如何結束)，
之後逾時或失敗的才會計入。原版 dnspyre v3.12.0 會把它們計為 I/O 錯誤，因此透過 `DNSPYRE` 指定原版時，
可能只因為這個原因就得到 `INCONCLUSIVE`。請勿比較以不同 dnspyre 版本產生的報告，應重新測量兩個 ShadowDNS 版本。

結果為 `INCONCLUSIVE` 時：

1. 查看報告中 **Group verdicts** 列出的原因。
2. 減少電腦上的其他工作，並確認記憶體或 CPU 是否不足。
3. 使用 `BASE=HEAD CANDIDATE=HEAD` 執行 A/A 校準。如果結果仍是 `INCONCLUSIVE`，表示這台電腦在目前的設定下
   無法提供可靠的判定。
4. 如果要重新比較，請保留先前的報告，並說明每次執行的結果。不要反覆執行到通過為止，再只回報通過的那一次。

Perf-Guard 不會自動重跑，也不會自行調整門檻。

## 結束代碼

| 結果 | `benchmark compare` |
|---|---|
| `PASS` 或 `WARN` | 0 |
| 正式測試結果為 `INCONCLUSIVE` | 1 |
| 非正式測試已完成所有測量，結果為 `INCONCLUSIVE` | 0 |
| `FAIL`，不論是否為正式測試，包括完成所有測量後才發現答案錯誤 | 1 |
| 測量失敗或中斷，不論是否為正式測試 | 1 |
| 選項無效，或無法寫入報告 | 1 |

!!! note "結束代碼為 0 不一定代表通過"
    使用 `quick` 或限速時，只要完成測量且未發現錯誤答案就會回傳 0，但判定仍是 `INCONCLUSIVE`。`WARN` 也會回傳 0。
    以腳本處理結果時，請讀取 `result.json` 的 `status` 欄位。

`scripts/benchmark-compare.sh` 會回傳相同的代碼。建置失敗時，它會回傳建置指令的代碼；收到 SIGHUP、SIGINT 或 SIGTERM
時，則分別回傳 129、130 或 143。透過 Make 執行時，所有非零代碼都會換成 Make 自己的代碼，通常是 2。

## 閱讀報告

每次執行都會在新目錄中產生兩個檔案：

- `result.json`：包含所有記錄的數值，格式有版本編號。
- `report.html`：以表格與圖表呈現相同的資料，不需要網路或網頁伺服器。

建議依序查看以下部分：

1. **Group verdicts**：各組的判定、極差與原因。
2. **Median paired changes**：候選版本各項指標的變化。QPS 為正值代表進步，其他指標為正值則代表成本增加。
3. **Round issues**：只在發生問題時出現，列出失敗的版本，以及重現問題所需的設定。
4. **Paired rounds**：兩個版本每一輪的原始數值。
5. **Tools & builds**：各工具與執行檔的版本及 SHA-256。

破折號（`—`）代表沒有記錄到數值，不代表零。如果某組的測量結果無法比較，例如發生 `io_errors`，中位數變化會顯示為破折號，
但仍可在 **Paired rounds** 查看原始數值。

報告不包含主機名稱、帳號名稱或本機路徑，但會記錄作業系統、CPU 架構與數量、Go 版本、測試設定及執行時間。

Git 會忽略 `benchmark-results/`。舊的結果不會自動刪除，不再需要時請自行清理。

## 中斷與失敗

要停止測試，請按 Ctrl+C，或對 `scripts/benchmark-compare.sh` 傳送 SIGTERM 或 SIGHUP。
腳本會停止測試，等待已完成的測量結果寫入報告，再清理暫存檔。尚未完成的測量不會保留。
如果在建置階段中斷，則不會產生報告。

以下原因會列在 **Round issues**。發生任何一種情況都會提早結束測試，並回傳非零代碼：

| 原因 | 說明 |
|---|---|
| `interrupted` | 測試因收到訊號而中斷 |
| `measurement_failed` | 伺服器或壓測工具無法完成測量 |
| `shutdown_failed` | 測量已完成並保留，但伺服器未正常停止，或無法刪除暫存資料 |
| `wrong_answer` | 答案錯誤，判定為 `FAIL` |

如果在伺服器關閉期間收到訊號，同時又無法刪除暫存資料，報告可能只列出 `shutdown_failed`，
不會列出 `interrupted`。此時結束代碼仍不為零，已完成的測量也會保留。

### 暫存檔

匯出的原始碼、建置結果、執行檔副本與合成資料都會放在 `TMPDIR`；如果沒有設定，則使用 `/tmp`。這個目錄必須：

- 已經存在，而且路徑不要太長；
- 允許執行程式，因此不能位於以 `noexec` 掛載的檔案系統；以及
- 有足夠空間存放建置結果與一整份合成資料。

有些 Linux 系統會將 `/tmp` 放在記憶體中，大量資料會和伺服器爭用記憶體。此時請改用磁碟上的目錄：

```bash
mkdir -p "$HOME/bench-tmp"
TMPDIR="$HOME/bench-tmp" make perf-guard
```

程式無法處理 SIGKILL。如果用它強制結束腳本，測試程式或伺服器可能仍在執行，暫存檔也會留下。
請先停止這些程序，再從 `TMPDIR` 刪除殘留的 `shadowdns-compare*`、`shadowdns-benchmark-*` 與
`shadowdns-load-*` 目錄。

## `compare` 與 `run` 的差異

`make benchmark` 使用的 `benchmark run` 只測量一個版本，不判斷效能是否退步。兩個指令處理問題的方式也不同：

| 情況 | `run` | `compare` |
|---|---|---|
| 完成時的狀態 | `COMPLETE`，不代表效能判定 | `PASS`、`WARN`、`INCONCLUSIVE` 或 `FAIL` |
| 執行檔 | 直接使用原檔，測試期間請勿重新建置或替換 | 測量前先複製，之後重新建置也不影響測試 |
| 輸出目錄已有報告 | 測量後才拒絕寫入 | 測量前就拒絕執行 |
| 測量失敗或中斷 | 不產生報告 | 產生報告，保留已完成的測量 |
| 測量有效，但關閉或清理失敗 | 不產生報告 | 保留測量結果，並標記 `shutdown_failed` |
| 答案錯誤 | 報告標記為 `INVALID`，結束代碼為 1 | 判定為 `FAIL`，結束代碼為 1 |
| `INCONCLUSIVE` | 結束代碼為 0 | 正式測試的結束代碼為 1 |
| 伺服器記錄 | 顯示於終端機 | 不顯示 |

如果 `compare` 回報 `measurement_failed`，可以用 `run` 搭配相同的執行檔、資料與查詢情境，查看伺服器記錄。

## CI 中的效能檢查

GitHub Actions 的 Benchmark workflow 也會執行相同的效能測試，但結果僅供參考，不能取代在本機執行的 `standard`。
共用執行環境的速度並不固定，資源變化也可能看起來像效能退步。

!!! warning "CI 通過不代表 Perf-Guard 通過"
    CI 不會因為效能變差或數字不穩定而阻擋合併。即使檢查顯示通過，報告中的比較結果仍可能是 `FAIL` 或
    `INCONCLUSIVE`。請查看報告中的判定，並以本機執行的 `standard` 作為決定依據。

### Pull request

每個以 `main` 為目標的 pull request 都會用 Tiny 資料與 Mixed 查詢，執行一次簡短的 UDP 吞吐量測試。
測試會先執行別名模式，再執行獨立模式，各暖機 5 秒、測量 15 秒、執行 1 輪。即使別名模式失敗，仍會繼續測試獨立模式。
目的是確認測試能正常執行且答案正確，不會比較兩個版本。

另有只在 pull request 執行的 `checks` job，用來檢查效能測試工具本身：

- `make benchmark-test`
- `make benchmark-lint`
- `scripts/test-benchmark-compare.sh`
- `scripts/test-ci-benchmark.sh`
- 一項回歸測試，確認壓測工具會等待已送出的查詢，且仍會回報真正的逾時

CI 不會定期執行效能測試，也不會在 pull request 中留言。

### 手動執行

CI 使用所選 workflow 版本指定的 Go 工具鏈。若任一版本需要更新的工具鏈，建置可能失敗。若要比較不同的 Go runtime，請用指定的 Go 版本分別建置兩個執行檔，再於本機比較。

從 Actions 頁面啟動 Benchmark workflow，並填寫所選測試適用的欄位：

| 欄位 | 適用範圍 | 可用的值 |
|---|---|---|
| `suite` | – | `throughput`（預設）、`startup`、`capacity`、`reload`、`soak`、`all`（不含 soak）或 `compare` |
| `profile` | `compare` 以外的測試 | `tiny`（預設）、`small` 或 `medium` |
| `mode` | `compare` 以外的測試 | `both`（預設，兩種模式都測）、`alias` 或 `standalone` |
| `scenario` | 僅 `throughput` | `mixed`（預設），或 CLI 支援的其他情境 |
| `change_percent` | 僅 `reload` | `1`（預設）、`0` 或 `100` |
| `preset` | 僅 `compare` | `quick`（預設）或 `standard` |
| `baseline` | 僅 `compare` | 本 repository 的分支、標籤或 commit SHA，預設為 `main` |
| `candidate` | 僅 `compare` | 可用的值與 `baseline` 相同。留空時使用啟動 workflow 時所選的 commit |

`throughput` 固定暖機 5 秒、測量 15 秒。`soak` 每種模式測量 1 小時，因此選擇 `both` 至少需要 2 小時。

`baseline` 與 `candidate` 會在開始執行時解析為固定的 commit，之後推送的修改不會影響比較對象。
有兩個預設值與 `make perf-guard` 不同：預設組合是 `quick`，基準版本是 `main`。

`full` 只能在自己的電腦上執行，因為 8 小時 24 分鐘的負載時間超出 GitHub 代管執行環境單一 job 的限制。
Large 與 XLarge 資料也請在本機測試。

### 執行結果

若 Capacity 判定為 `INCONCLUSIVE`，請查看 `result.json` 中容量資料的 `steps[].reasons`。摘要只列出已驗證的下限，不列出各步驟的原因。

每次執行都會在 workflow 執行頁面顯示英文摘要（GitHub Job Summary），並提供名為
`benchmark-results-<run attempt>` 的 artifact，內含各項結果的 JSON 與 HTML 報告。即使 job 失敗，也會上傳已經產生的檔案。

| 結果 | CI 檢查 |
|---|---|
| 單一版本的測試結果為 `COMPLETE`，即使有 I/O 錯誤 | 通過 |
| 單一版本的測試結果為 `INCONCLUSIVE`，且 `benchmark run` 的結束代碼為 0 | 通過，但顯示警告 |
| 版本比較只因效能門檻而判為 `FAIL` 或 `WARN` | 通過，但顯示警告 |
| 版本比較只因結果不穩定、`io_errors`、缺少指標（`_unavailable`）或非正式測試而判為 `INCONCLUSIVE` | 通過，但顯示警告 |
| 版本比較中有測量未通過一致性檢查：原因為 `invalid_measurement`，或任一版本列有無效原因 | 失敗，即使 `benchmark compare` 的結束代碼為 0 |
| 答案錯誤，或單一版本的測試結果為 `INVALID` | 失敗 |
| 建置失敗、測試執行錯誤、中斷或提早中止 | 失敗 |
| 缺少報告 | 失敗 |

警告會顯示在 workflow 執行頁面，並列出報告記錄的狀態。CI 不會改寫報告中的判定。
