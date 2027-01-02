# Kịch bản Demo Trực Tiếp 5–7 Phút (Real Mini-Chaos → AI → Knowledge Flywheel)

Kịch bản này dùng **lỗi thật** (không bắn webhook JSON giả) thông qua `tools/edge-probe` + `toxiproxy` + `deploy/compose.demo.yaml`, gắn trực tiếp với thiết bị `ACTIVE` thật (`srv-api-prod-01`) trong topology của `core-backend`.

## Chuẩn bị trước buổi demo (~30 giây)

1. Đảm bảo local Docker stack (`ar-imms`) đang chạy (`core-backend`, `sre-agent`, `grafana`, `prometheus`, `loki`, `tempo`, `otel-gateway`, `nats`, `qdrant`).
   > **Lưu ý quan trọng:** `core-backend` local **bắt buộc** chạy kèm `-f deploy/compose.bootstrap.yaml` để bật `RESTATE_HOST_ENABLED=true` (lắng nghe cổng `9080` cho Restate). Nếu thiếu file này, workflow tự động (`IncidentInvestigationWorkflow`, `MaintenanceWindowWorkflow`) sẽ kẹt ở trạng thái `REQUESTED`.
2. Khởi động cụm mini-chaos demo, gắn `labels.node_id` + QR mapping cho `srv-api-prod-01` và đồng bộ rule cảnh báo nhanh (`20s`):

```powershell
cd d:\Code\Projects\ar-imms\ar-imms-infra
.\scripts\demo.ps1 up
.\scripts\demo.ps1 status
```

Các cổng local (không đụng `sre-agent:18090`):
- **Web UI**: `http://localhost:3000/incidents` (nếu đang chạy frontend)
- **Core API**: `http://127.0.0.1:18080`
- **Grafana**: `http://127.0.0.1:13000`
- **Edge Gateway**: `http://127.0.0.1:18085`
- **Edge Chaos Control**: `http://127.0.0.1:19091/chaos/state`
- **Edge Loadgen Control**: `http://127.0.0.1:18095/control/profile`
- **Toxiproxy API**: `http://127.0.0.1:18474/proxies/edge-worker/toxics`

---

## Cốt truyện thuyết trình (5–7 phút)

### 0:00 – 1:30 | Sự cố ổ đĩa thật (`ENOSPC`) → Grafana hú còi → Incident `LINKED`
**Lời dẫn:** *"Thay vì giả lập webhook JSON, hệ thống sẽ gây đầy phân vùng thật trên service `edge-worker` đại diện cho node `srv-api-prod-01`."*

```powershell
.\scripts\demo.ps1 start-disk
```

- Đợi **30–45 giây** (chu kỳ eval `30s`, `for: 20s`).
- Mở **Grafana** → **Alerting** hoặc **Explore (Loki)**:
  - Query Loki: `{service_name="edge-worker"} |= "no space left"` — cho thấy log lỗi `ENOSPC` thật kèm `host_name="srv-api-prod-01"` và `trace_id`.
- Chạy `.\scripts\demo.ps1 status` hoặc mở **`/incidents`**:
  - Rule **`Storage Disk Space Exhausted (ENOSPC)`** chuyển `Alerting`, bắn webhook thật về `core-backend`.
  - Xuất hiện **Incident** mới gắn **`LINKED`** vào asset `srv-api-prod-01` (`11000000-0000-4000-8000-000000000001`), **không** bị `UNRESOLVED`.

### 1:30 – 2:30 | AI SRE điều tra tự động (Gemini live)
**Lời dẫn:** *"Kỹ sư không cần mở 4 dashboard rời rạc. AI SRE đã tự đọc số liệu Prometheus, log Loki, trace Tempo và runbook trong Qdrant."*

- Mở chi tiết Incident vừa tạo trên **`/incidents`**.
- Chỉ ra **Investigation Brief** do Gemini tổng hợp (real numbers, nguyên nhân nghi ngờ `storage`/WAL đầy, checklist đề xuất, trích dẫn runbook).
- Có thể mở **AI SRE Copilot** hỏi nhanh:
  > *"Tình trạng hiện tại của `srv-api-prod-01` có lỗi ổ đĩa hay timeout nào không? Tóm tắt ngắn gọn và dẫn chứng nguồn."*

### 2:30 – 3:30 | Cửa sổ bảo trì & nén cảnh báo rác
**Lời dẫn:** *"Trước khi kỹ sư xuống phòng máy xử lý ổ đĩa, ta mở Maintenance Window để hệ thống nén alert rác phát sinh trong lúc bảo trì."*

- Tạo Maintenance Window `ACTIVE` cho `srv-api-prod-01` qua UI hoặc `POST /api/v1/scheduling/windows`.
- (Tùy chọn) Bắn thêm tải lỗi để chứng minh không sinh cảnh báo rác:
  ```powershell
  .\scripts\demo.ps1 start-spike
  ```
- Cho thấy các alert mới bị đánh dấu `suppressed=true` (`SCHEDULED_WINDOW`).
- Sau khi đóng cửa sổ, cho thấy thống kê `reconciled_alert_count` để kỹ sư không bỏ sót cảnh báo nào xảy ra trong giờ bảo trì.

### 3:30 – 4:45 | Bảo trì tại chỗ (AR / Web)
**Lời dẫn:** *"Kỹ sư hiện trường đi xuống đúng rack, quét QR thiết bị để xác nhận không thao tác nhầm server."*

- Chuyển trạng thái thiết bị sang `MAINTENANCE` (khóa an toàn) bằng `POST /api/v1/maintenance-activities/:id/start`.
- **Quét QR xác minh đúng `srv-api-prod-01`** bằng `POST /api/v1/maintenance-activities/:id/qr-verifications` (dùng mã QR lấy từ `GET /api/v1/asset-topology/assets/11000000-0000-4000-8000-000000000001/qr` hoặc in ra lúc chạy `demo.ps1 up`).
  > **Lưu ý thứ tự API:** `qr-verifications` chỉ chấp nhận khi activity đã ở trạng thái `IN_PROGRESS` (sau khi gọi `start`; nếu gọi khi còn `PLANNED` sẽ trả `409 Conflict`).
- Tick hoàn tất từng bước trong checklist, đính kèm ảnh/bằng chứng nghiệm thu.
- Hoàn tất activity (`complete`, `RESOLVED_CONFIRMED`) → hệ thống tự mở khóa thiết bị về `ACTIVE`.

### 4:45 – 6:00 | Khắc phục thật, Auto-Resolve & Vòng lặp tri thức (Knowledge Flywheel)
**Lời dẫn:** *"Giải phóng dung lượng thật để hệ thống tự phục hồi, sau đó dạy AI nhớ lại ca xử lý này cho những lần sau."*

```powershell
.\scripts\demo.ps1 recover
```

- Đợi **30–60 giây** rồi chạy `.\scripts\demo.ps1 status`:
  - `edge-worker` dọn sạch file tạm trong `/sandbox/quota`, trả về baseline `2 RPS / 0% fail`.
  - Alert `arimms_storage_disk_enospc` tự chuyển về **`resolved`** (`noDataState: OK`).
- Đóng Incident và gửi feedback kỹ sư (`verified_by_engineer: true`, nguyên nhân gốc & cách khắc phục).
- Quay lại **AI SRE Copilot** và hỏi đúng triệu chứng cũ:
  > *"Nếu `srv-api-prod-01` gặp lỗi ENOSPC khi ghi quota WAL thì xử lý thế nào?"*
- AI **trích dẫn lại chính ca vừa sửa xong** dưới dạng `case://<incident_id>` (domain `storage`!).

---

## Kịch bản dự phòng cho Q&A

| Kịch bản | Lệnh | Điều chứng minh |
| --- | --- | --- |
| **Flash Sale (tải + lỗi 35%)** | `.\scripts\demo.ps1 start-spike` | `traces_spanmetrics_calls_total` & `arimms_service_error_rate_high` + log burst |
| **Mạng lag (Toxiproxy 1.2s ± 300ms)** | `.\scripts\demo.ps1 start-netlag` | `traces_spanmetrics_latency_bucket` tăng vọt & `arimms_service_latency_p95_high` |
| **Phục hồi sạch** | `.\scripts\demo.ps1 recover` | Tắt mọi chaos hook/toxic, đưa RPS & lỗi về baseline |
| **Reset cho lượt demo mới** | `.\scripts\demo.ps1 reset -CleanWindows` | `recover` + hủy các maintenance window đang mở |
| **Tắt cụm demo (giữ stack chính)** | `.\scripts\demo.ps1 down` | Dừng & xóa 4 container demo, không ảnh hưởng `core-backend`/`grafana` |
