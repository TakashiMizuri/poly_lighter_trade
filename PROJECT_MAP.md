# PROJECT_MAP — карта репозитория POLY_LIGHTER

Краткая навигация для ИИ и людей. Детали стратегии — в `docs/`, деплой — в `INSTRUCTIONS.md`.  
**Обновляй эту карту**, когда меняется структура, ответственность пакетов или критичные потоки.

Последняя актуализация: 2026-12-19 (SL watcher — event-driven по стриму; плановый выход приоритетнее account/price-probe, `exit_late` снова работает; аварийный reduce привязывается к исходному `exit_pending` и книгируется через refine/repair; last/mark больше не считается fill; в `windows` есть `sl_path`/`stop_observed_px`, `/api/stats` считает SL-метрики; снимок прода с VPS скрипт кладёт в `diagnostics/<диапазон окон>/`, прошлый снимок не затирает).

---

## 1. Что это

**POLY_LIGHTER_1** — бот: сигнал с Polymarket BTC 5m Up/Down → исполнение на Lighter BTC-perp (mainnet).  
Не ставка на Polymarket. Не fade. Отдельный compose/счёт/Telegram от Donchian (`/opt/donchian`).

| Слой | Технология |
|------|------------|
| Backend | Go (`backend/`), SQLite WAL |
| Frontend | React + TS + Vite + Tailwind (`frontend/`) |
| Deploy | Docker Compose, VPS `/opt/poly-lighter`, dashboard `:8081` |

---

## 2. Дерево (смысловое)

```
poly_lighter_trade/
├── AGENTS.md                 # правила для ИИ
├── PROJECT_MAP.md            # эта карта
├── README.md                 # обзор продукта
├── INSTRUCTIONS.md           # VPS / deploy / диагностика
├── BOTS_CLOCK_AND_LAG_CONTEXT.md  # контекст часов/лага (два бота)
├── docs/                     # startpack + STRATEGY_IMPLEMENTATION_RU.md
├── docker-compose.yml
├── .env.example
├── deploy/                   # Caddyfile (опционально, осторожно с Donchian)
├── scripts/                  # helpers (offset, live_vs_backtest.py, fetch_diagnostic.py)
├── backend/
│   ├── cmd/bot/main.go       # entrypoint процесса
│   └── internal/
│       ├── engine/           # торговый цикл, состояние, flatten/halt
│       ├── strategy/         # gate + stop math (чистая логика)
│       ├── exchange/lighter/ # HTTP + signer + trades/fills
│       ├── polymarket/       # Gamma + CLOB WS/REST
│       ├── binance/          # shadow 1s/5m
│       ├── store/            # SQLite: windows, orders, state
│       ├── api/              # HTTP API дашборда
│       ├── config/           # env → Config
│       ├── clock/            # окна 5m, sleep
│       ├── telegram/ + notify/
│       └── flog/             # JSONL файловые логи
└── frontend/
    └── src/
        ├── Dashboard.tsx     # основной UI
        ├── api.ts            # клиент к backend
        ├── App.tsx, Login.tsx
        └── components/ui/    # UI-kit
```

Не коммитить: `.env`, `data/`, `diagnostics/`, `poly-lighter-diagnostic/`, сырые дампы с секретами.

---

## 3. Критичный поток (runtime)

```
main.go
  → config.Load
  → store / lighter HTTP+Signer / polymarket / binance / notify
  → engine.Bootstrap (flat check, leverage, cancel_all)
  → engine.Run loop:
       wait/prewarm → arm(slug, WS book, nonce, Lighter DNS, ready eq/px)
       → decide @ window open (gate)
       → MarketIOC entry (deadline EntryMaxLag); no account GET before the order. DNS/dial before the write is a venue skip. A short REST dial uses the last good IP
       → if submit ack lost (timeout/reset): reconcile, do not assume reject
       → confirm fill + stop-loss; lost stop ack reconciles on its own budget and stays unknown until REST says the order is absent
       → hold → stream-price watcher будит ценовой SL раньше 1s poll → resolveStopWatchdogAt (после account-flat проверки) / detectExit / flatten
       → exitAt reached → settle planned window_close BEFORE any account/price probe (250ms guard before it); only an already-observed stream stop hit is handled first. A passive AccountUrgent probe is capped 500ms so it cannot hide a price stop
       → settle: one reduce; on the boundary, no pre-close tape and cancel+IOC deadline leaves T+2 for decide; exit px/PnL only from actual tape/order fills — last/mark is never booked as a fill. Missing fill remains exit_pending; `exit_late`/streak is set when scheduled flat is not confirmed by the boundary (timeout alone is not late)
       → decide refreshes a stale equity/price snapshot once inside the entry budget; the dashboard lag is the local sendTx ack, and a sub-second exchange created_at is stored beside it
       → Lighter stream (wss …/stream) sends jsonapi/sendtx and pushes fills + last; REST is the fallback when the socket is down. A write error after the attempt is ambiguous and is not retried with a new nonce. A stream fill is final when the order is terminal or size has reached the request; trades are deduped by trade id. Ping every 60s, reconnect on drop
       → a boundary close does not cancel the stop unless the IOC still fits; if both do not fit, the position stays and the window is not booked closed. An unpriced exit (window_close, sl, closed_away, stop_missing) is repaired on a timer from the tape, then from the order's filled quote, using the exit client id or the stop client id when no exit row exists
       → exit_pending remembers the original WindowTS: the next emergency reduce is written to that window (not the new skipped one), its fill goes through refineExitAsync/repair, and the window exits exit_pending. `entry_unfilled_after_send` ends with state=skip
       → SL telemetry: sl_path (watchdog/exchange), stop_observed_px; store.ComputeStats считает sl_mean/p50/p90/max, split до/после сигнала, watchdog/exchange и sl_cost_usd → dashboard
       → shadow binance (shadow columns only)
  ↔ api.Server (dashboard, kill/resume, status)
```

**Жёсткие места риска:** ambiguous `sendTx` (см. `lighter.IsAmbiguousSubmit` → reconcile через `confirmLiveFill`); потерянный ack стопа — unknown, не `stop_missing`, и `cancel_all` только после подтверждённого flat; выход на границе не считается fill, пока лента или filled quote ордера не дали цену; last/mark — не fill и никогда не пишется в PnL; один in-flight reduce, пока счёт не flat; flatten/prewarm сохраняет исходный `WindowTS`; `entry_unconfirmed` — HALT, пока чтение ордера не завершилось. Терминальный нулевой филл, либо absent + flat + пустая лента, это skip без HALT; таймаут по-прежнему HALT. Общий VPS clock с Donchian.

---

## 4. Backend packages — куда идти

| Пакет | Ответственность | Ключевые файлы |
|-------|-----------------|----------------|
| `engine` | Оркестрация окна, позиции, halt/kill, timing traces | `engine.go` (types), `lifecycle.go`, `entry.go`, `exit.go` (flatness/settle/watchdog), `risk.go`, `shadow.go`, `persist.go`, `trace.go`, `snapshot.go` |
| `strategy` | Порог/спред → side; stop price; lot floor | `gate.go`, `stop.go` |
| `exchange/lighter` | REST + stream (sendtx, филлы, last), подпись, ambiguous submit, DNS-кэш | `http.go`, `stream.go`, `dial.go`, `signer.go`, `trades.go`, `ambiguous.go` |
| `polymarket` | Событие/slug, book quotes | `client.go` |
| `binance` | Shadow close / stop-hit proxy | `client.go` |
| `store` | Persistence windows/orders/events/global | `store.go`, `timings.go` |
| `config` | Env, валидация, slug helper | `config.go` |
| `clock` | `WindowOf`, sleep until | `clock.go` |
| `api` | Auth cookie, REST для UI | `server.go` |
| `telegram` / `notify` | Алерты | `bot.go`, `notify.go` |
| `flog` | Суточные JSONL | `flog.go` |

Тесты лежат рядом: `*_test.go` в том же пакете.

---

## 5. Frontend — куда идти

| Файл | Роль |
|------|------|
| `frontend/src/Dashboard.tsx` | Статус, окна, skip reasons (в т.ч. `order_failed` → «ордер не ушёл») |
| `frontend/src/TimingTimeline.tsx` | Таймлайн окна вокруг `:00`; кнопка «Гант» раскрывает пропорциональные полосы, `:00` — вертикальная линия |
| `frontend/src/timeline.ts` | Сборка точек из `WindowTimings` (смещения от `:00` и длительности шагов) |
| `frontend/src/api.ts` | Fetch API |
| `frontend/src/Login.tsx` | Пароль дашборда |
| `frontend/src/components/ui/*` | shadcn-подобные примитивы |

Локально Vite обычно на **5174** (Donchian — 5173).

---

## 6. Конфиг и данные

| Что | Где |
|-----|-----|
| Пример env | `.env.example` |
| Live env на VPS | `/opt/poly-lighter/.env` (не в git) |
| SQLite | `SQLITE_PATH` → обычно `/data/bot.db` |
| JSONL | `LOG_DIR` → `/data/logs/bot-YYYYMMDD.jsonl` |
| Compose | `docker-compose.yml` → сервисы `bot`, `web` |

Важные knobs: `PM_THRESHOLD`, `ENTRY_MAX_LAG_SECONDS`, `MARKET_SLIPPAGE`, `STOP_PRICE_PCT`, `LIGHTER_*`, `KILL_SWITCH`, `DRY_RUN`.

---

## 7. Документы — не путать роли

| Файл | Роль |
|------|------|
| `AGENTS.md` | Как ИИ обязан работать и какого качества код |
| `PROJECT_MAP.md` | Индекс структуры и ответственности |
| `README.md` | Человеческий обзор |
| `INSTRUCTIONS.md` | Deploy, wipe, снятие диагностики |
| `docs/POLY_LIGHTER_STARTPACK_1_1.md` | Live-канон стратегии (со стопом) |
| `docs/POLY_LIGHTER_STARTPACK_1.md` | Исторический hold-to-close без стопа |
| `docs/STRATEGY_IMPLEMENTATION_RU.md` | Алгоритм и сценарии как в коде |
| `BOTS_CLOCK_AND_LAG_CONTEXT.md` | Разбор часов/лага двух ботов (контекст) |
| `scripts/live_vs_backtest.py` | Live-сделки дашборда vs канон T+1 / SL 0.125% на наших `p_up`. Правило для ИИ — в `AGENTS.md` |

---

## 8. Чеклист обновления карты

Обнови этот файл, если:

- [ ] добавлен/удалён/переименован пакет или entrypoint;
- [ ] сменилась ответственность слоя (например, fill-confirm уехал из engine в lighter);
- [ ] изменился критичный runtime-поток;
- [ ] появились новые обязательные ops-инварианты, о которых агент должен знать с порога.

Не тащи сюда простыни логов и временные гипотезы инцидентов — для этого диагностика / chat / context-доки.
