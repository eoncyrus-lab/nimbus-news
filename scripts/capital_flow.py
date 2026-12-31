#!/usr/bin/env python3
"""A股资金面汇总（轻量化重构版）。

数据源（全部国内直连，已彻底移除 2024 年 8 月停更的北向资金日净买接口）：
  - 沪深两融余额：上交所 `stock_margin_sse` + 深交所 `stock_margin_szse`
  - 个股主力净流入（可选，东财 push2 不可达时优雅降级为空列表）

契约（供 internal/source/market_briefing_ashare.go 调用）：
  python3 scripts/capital_flow.py --json-only
"""

import argparse
import contextlib
import io
import json
import os
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path

for _k in ("HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"):
    os.environ.pop(_k, None)

_TZ_BJ = timezone(timedelta(hours=8))
_MARGIN_CACHE = Path(__file__).resolve().parent.parent / "data" / "cache" / "margin_balance.json"


def _safe_float(val) -> float:
    try:
        f = float(val)
        return 0.0 if (f != f) else f
    except Exception:
        return 0.0


def _fetch_margin(ak) -> dict | None:
    now = datetime.now(_TZ_BJ)
    start_ds = (now - timedelta(days=14)).strftime("%Y%m%d")
    end_ds = now.strftime("%Y%m%d")

    sse_by_date: dict[str, float] = {}
    try:
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            df_sse = ak.stock_margin_sse(start_date=start_ds, end_date=end_ds)
        if df_sse is not None and len(df_sse) > 0:
            for _, row in df_sse.iterrows():
                d = str(row.get("信用交易日期", "")).strip().replace("-", "")
                val = _safe_float(row.get("融资融券余额")) / 1e8  # 元 → 亿
                if d and val > 0:
                    sse_by_date[d] = val
    except Exception:
        pass

    if not sse_by_date:
        return None

    # 对最近两个有上交所数据的日期，同步取对应深交所余额，保证日环比口径一致（沪+深）
    recent_dates = sorted(sse_by_date.keys())[-2:]
    totals: dict[str, float] = {}
    for ds in recent_dates:
        sz_val = 0.0
        try:
            with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                df_sz = ak.stock_margin_szse(date=ds)
            if df_sz is not None and len(df_sz) > 0:
                # 兼容字段名“融资融券余额”（深交所通常为亿元）
                col = "融资融券余额" if "融资融券余额" in df_sz.columns else None
                if col:
                    raw = _safe_float(df_sz.iloc[0][col])
                    sz_val = raw / 1e8 if raw > 1e6 else raw
        except Exception:
            pass
        if sz_val > 0:
            totals[ds] = round(sse_by_date[ds] + sz_val, 2)

    if not totals:
        return None

    # 结合磁盘缓存计算真实日环比
    history: dict[str, float] = {}
    try:
        if _MARGIN_CACHE.exists():
            raw = json.loads(_MARGIN_CACHE.read_text(encoding="utf-8"))
            if isinstance(raw, dict):
                history = {str(k): _safe_float(v) for k, v in raw.items()}
    except Exception:
        pass
    history.update(totals)
    ordered = sorted((d, v) for d, v in history.items() if v > 0)
    try:
        _MARGIN_CACHE.parent.mkdir(parents=True, exist_ok=True)
        _MARGIN_CACHE.write_text(json.dumps(dict(ordered[-15:]), ensure_ascii=False), encoding="utf-8")
    except Exception:
        pass

    latest_date, latest_bal = ordered[-1]
    chg_pct = 0.0
    if len(ordered) >= 2:
        prev_bal = ordered[-2][1]
        if prev_bal > 0:
            chg_pct = round((latest_bal - prev_bal) / prev_bal * 100.0, 2)

    return {
        "date": f"{latest_date[:4]}-{latest_date[4:6]}-{latest_date[6:8]}" if len(latest_date) == 8 else latest_date,
        "margin_balance": latest_bal,
        "total_change_pct": chg_pct,
    }


def _fetch_main_inflow(ak, top_n: int) -> list[dict]:
    try:
        import pandas as pd
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            df = ak.stock_individual_fund_flow_rank(indicator="今日")
        if df is None or len(df) == 0:
            return []
        col = next((c for c in ["今日主力净流入-净额", "主力净流入-净额"] if c in df.columns), None)
        if not col:
            return []
        df = df.copy()
        df["_net"] = pd.to_numeric(df[col], errors="coerce")
        df = df.dropna(subset=["_net"]).nlargest(top_n, "_net")
        out = []
        for _, r in df.iterrows():
            net_yi = round(float(r["_net"]) / 1e8, 2)
            if net_yi <= 0:
                continue
            out.append({
                "code": str(r.get("代码", "")).strip().zfill(6),
                "name": str(r.get("名称", "")).strip(),
                "net_inflow": net_yi,
            })
        return out
    except Exception:
        return []


def main() -> int:
    parser = argparse.ArgumentParser(description="A股资金面汇总")
    parser.add_argument("--json-only", action="store_true", help="仅输出 JSON")
    parser.add_argument("--no-northbound", action="store_true", help="兼容参数（已默认关闭北向）")
    parser.add_argument("--top", type=int, default=5, help="主力净流入 Top N")
    args = parser.parse_args()

    import akshare as ak
    from utils import install_network_timeouts
    install_network_timeouts(10)

    margin = _fetch_margin(ak)
    main_inflow = _fetch_main_inflow(ak, args.top)
    payload = {
        "type": "capital_flow_report",
        "date": datetime.now(_TZ_BJ).strftime("%Y-%m-%d"),
        "margin": margin,
        "main_capital_inflow": main_inflow,
    }
    if args.json_only:
        print(json.dumps(payload, ensure_ascii=False))
        return 0

    lines = [f"💰 A股资金面 ({payload['date']})"]
    if margin:
        lines.append(f"两融余额: {margin['margin_balance']:.0f}亿 ({margin['total_change_pct']:+.2f}%)")
    if main_inflow:
        lines.append("主力净流入 Top5:")
        for c in main_inflow:
            lines.append(f"  · [{c['code']}] {c['name']} +{c['net_inflow']:.1f}亿")
    print("\n".join(lines))
    return 0


if __name__ == "__main__":
    sys.exit(main())
