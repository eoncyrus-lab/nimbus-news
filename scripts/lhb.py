#!/usr/bin/env python3
"""A股龙虎榜汇总（轻量化重构版）。

数据源（全部国内直连，仅 2 次批量接口，彻底消除原版 N+1 逐股查询超时）：
  - 龙虎榜个股明细：`stock_lhb_detail_em` (~0.5s)
  - 机构席位买卖统计：`stock_lhb_jgmmtj_em` (~0.5s)

契约（供 internal/source/market_briefing_ashare.go 调用）：
  python3 scripts/lhb.py --json-only
"""

import argparse
import contextlib
import io
import json
import os
import sys
from datetime import datetime, timedelta, timezone

for _k in ("HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"):
    os.environ.pop(_k, None)

_TZ_BJ = timezone(timedelta(hours=8))


def _safe_float(val) -> float:
    try:
        f = float(val)
        return 0.0 if (f != f) else f
    except Exception:
        return 0.0


def _pick_col(df, candidates: list[str]) -> str | None:
    for c in candidates:
        if c in df.columns:
            return c
    return None


def _fetch_lhb(ak, min_net_wan: float, top_n: int):
    now = datetime.now(_TZ_BJ)
    min_net_yuan = min_net_wan * 1e4  # 万元 → 元（东财净买额原始单位为元）

    target_date = None
    stocks = []
    for delta in range(0, 6):
        dt = now - timedelta(days=delta)
        ds = dt.strftime("%Y%m%d")
        try:
            with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                df = ak.stock_lhb_detail_em(start_date=ds, end_date=ds)
        except Exception:
            continue
        if df is None or len(df) == 0:
            continue
        target_date = dt.strftime("%Y-%m-%d")
        code_col = _pick_col(df, ["代码"])
        name_col = _pick_col(df, ["名称"])
        chg_col = _pick_col(df, ["涨跌幅"])
        net_col = _pick_col(df, ["龙虎榜净买额", "净买额"])
        reason_col = _pick_col(df, ["上榜原因", "解读"])
        if not (code_col and name_col and net_col):
            break

        # 同一只股票可能因多条原因上榜，按代码去重保留净买额绝对值最大的一条
        by_code = {}
        for _, row in df.iterrows():
            code = str(row.get(code_col, "")).strip().zfill(6)
            name = str(row.get(name_col, "")).strip()
            net_val = _safe_float(row.get(net_col))
            if not code or not name or abs(net_val) < min_net_yuan:
                continue
            raw_reason = row.get(reason_col, "") if reason_col else ""
            reason = "" if raw_reason is None or (isinstance(raw_reason, float) and raw_reason != raw_reason) else str(raw_reason).strip()
            if reason.lower() == "nan":
                reason = ""
            item = {
                "code": code,
                "name": name,
                "change_pct": round(_safe_float(row.get(chg_col)) if chg_col else 0.0, 2),
                "net_amount": round(net_val, 2),
                "reason": reason,
            }
            prev = by_code.get(code)
            if prev is None or abs(item["net_amount"]) > abs(prev["net_amount"]):
                by_code[code] = item
        stocks = sorted(by_code.values(), key=lambda x: abs(x["net_amount"]), reverse=True)[:top_n]
        break

    buy_stocks = []
    sell_stocks = []
    if target_date:
        ds = target_date.replace("-", "")
        try:
            with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                jg_df = ak.stock_lhb_jgmmtj_em(start_date=ds, end_date=ds)
            if jg_df is not None and len(jg_df) > 0:
                code_col = _pick_col(jg_df, ["代码"])
                name_col = _pick_col(jg_df, ["名称"])
                net_col = _pick_col(jg_df, ["机构买入净额", "净买额"])
                if code_col and name_col and net_col:
                    rows = []
                    for _, r in jg_df.iterrows():
                        rows.append((
                            str(r.get(code_col, "")).strip().zfill(6),
                            str(r.get(name_col, "")).strip(),
                            _safe_float(r.get(net_col)),
                        ))
                    buys = sorted([x for x in rows if x[2] > 0], key=lambda x: x[2], reverse=True)
                    sells = sorted([x for x in rows if x[2] < 0], key=lambda x: x[2])
                    seen_b, seen_s = set(), set()
                    for c, n, _ in buys:
                        if c not in seen_b and len(buy_stocks) < 5:
                            seen_b.add(c)
                            buy_stocks.append({"code": c, "name": n})
                    for c, n, _ in sells:
                        if c not in seen_s and len(sell_stocks) < 5:
                            seen_s.add(c)
                            sell_stocks.append({"code": c, "name": n})
        except Exception:
            pass

    return {
        "type": "lhb_report",
        "date": target_date or now.strftime("%Y-%m-%d"),
        "stocks": stocks,
        "institution": {
            "buy_stocks": buy_stocks,
            "sell_stocks": sell_stocks,
        },
    }


def main() -> int:
    parser = argparse.ArgumentParser(description="A股龙虎榜汇总")
    parser.add_argument("--json-only", action="store_true", help="仅输出 JSON")
    parser.add_argument("--min-net", type=float, default=2000.0, help="最低净买额绝对值（万元，默认 2000）")
    parser.add_argument("--top", type=int, default=8, help="返回前 N 只个股（默认 8）")
    args = parser.parse_args()

    import akshare as ak
    from utils import install_network_timeouts
    install_network_timeouts(15)

    payload = _fetch_lhb(ak, args.min_net, args.top)
    if args.json_only:
        print(json.dumps(payload, ensure_ascii=False))
        return 0

    lines = [f"🐉 龙虎榜 ({payload['date']})"]
    for st in payload["stocks"][:5]:
        lines.append(f"• [{st['code']}] {st['name']} {st['change_pct']:+.2f}% 净{st['net_amount']/1e8:+.2f}亿")
    if payload["institution"]["buy_stocks"]:
        names = ", ".join(s["name"] for s in payload["institution"]["buy_stocks"][:3])
        lines.append(f"机构买入: {names}")
    print("\n".join(lines))
    return 0


if __name__ == "__main__":
    sys.exit(main())
