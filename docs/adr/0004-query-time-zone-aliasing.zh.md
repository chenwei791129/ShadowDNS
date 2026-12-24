# 查詢時才由 root zone 產生 backup zone 的答案

ShadowDNS 先將查詢的 backup zone 名稱改寫為對應的 root zone 名稱，查詢後再將答案改寫回來。若每個 backup zone 都載入一份 root zone，backup zone 多時，重複的記錄就會占用大部分記憶體。代價是每次回應 backup zone 查詢或傳送 backup zone 時都要改寫。

Backup zone 可以自行提供 TXT、MX 與 SRV 記錄，因為郵件和驗證記錄常隨網域而異。基於相同理由，若名稱中有以底線開頭的 label，例如憑證驗證記錄，也可以提供 CNAME，但 wildcard 除外。其他資料一律來自 root zone；若載入 backup zone 的所有 CNAME，就會失去大部分節省的記憶體。

## 影響

- 記錄的擁有者名稱一律改寫。記錄內容中的名稱預設只有在屬於 root zone 時才改寫，因此不會影響指向第三方的目標。若第三方要求在目標名稱中間嵌入網域名稱，別名群組也可啟用中段改寫。
- TXT 內容視為不透明資料，不會改寫。
- 若 ShadowDNS 無法改寫記錄中的名稱，就會從 backup zone 的回應與傳送內容中排除該筆記錄，並記錄警告。空答案比洩漏 root zone 安全。含有名稱的新記錄類型在獲得支援前也一律排除。
- Backup zone 沿用 root zone 的 SOA 序號。Root zone 變更時，backup zone 的次要伺服器也會更新；若只改 backup zone 自有的記錄，序號不會自動增加。
