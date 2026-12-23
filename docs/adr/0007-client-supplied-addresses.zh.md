# 不讓用戶端自報的位址通過存取規則

選擇 view 時可能用到兩種位址：連線的真實來源，以及解析器透過 EDNS Client Subnet（ECS）回報的子網路。公共解析器會隱藏使用者的位置，因此 ECS 能讓依地區提供的答案更準確。但任何用戶端都能送出任意的 ECS 值，所以 ShadowDNS 只將 ECS 用於 geo rule，access rule 則一律檢查真實來源位址。

若所有規則都改用 ECS 位址，實作會更簡單，但偽造的子網路就可能選到只供內部網路使用的 view。

## 影響

- Geo rule 用來導流，不能保護資料。若要限制 view 的存取權，必須使用 access rule。
- ECS 處理預設關閉。
- DoH 使用 TCP 來源位址，忽略 `X-Forwarded-For` 與 `Forwarded`。若前方有反向代理，所有用戶端看起來都來自該代理。若要採信轉送的位址，必須明確列出可信任的代理。
- DoH 用戶端仍可透過 ECS 回報子網路，限制與 UDP、TCP 相同。
