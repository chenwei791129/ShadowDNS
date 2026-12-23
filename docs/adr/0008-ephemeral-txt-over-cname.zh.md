# 讓 ephemeral TXT 記錄優先於 CNAME

ACME DNS-01 驗證常以 CNAME 將 `_acme-challenge` 委派給其他供應商。依 RFC 1034 §3.6.2，查詢該名稱的 TXT 會跟隨 CNAME，因此查不到透過 ephemeral API 寫入的 TXT。ShadowDNS 在此刻意偏離 RFC：只要 ephemeral TXT 記錄仍有效，就先回傳它，不再跟隨 CNAME。

直接在 zone 檔加入 TXT 也可行，但每次驗證都要修改檔案並重新載入。改用覆寫，則只在 ephemeral record 有效期間偏離標準。這項行為不另設開關，因為少了它，API 就無法支援這個主要用途。

## 影響

- 只影響 TXT 查詢，其他查詢的結果不變。
- 若 zone 中已有同名的 TXT 記錄，仍優先於 ephemeral record。
- 在 ephemeral record 過期或刪除前，同一名稱的 TXT 與 CNAME 查詢結果依 RFC 判定並不一致。記錄一旦過期或刪除，就立即恢復標準行為。
- Root zone 與 backup zone 的行為相同。
