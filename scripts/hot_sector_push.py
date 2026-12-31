#!/usr/bin/env python3
"""A股热门板块扫描（轻量化重构版）。

使用同花顺行业板块汇总（akshare `stock_board_industry_summary_ths`，~0.5s）替代原
3200+ 行含 Eastmoney 超时与废弃通道的单体脚本。代码映射采用本地 7 天磁盘缓存。

契约（供 internal/source/market_briefing_ashare.go 调用）：
  python3 scripts/hot_sector_push.py --json-only --top 5
  输出 JSON: {"sectors": [{"name", "rank", "change_pct", "leaders": [{"code", "name", "change_pct"}]}]}
"""

import argparse
import contextlib
import io
import json
import os
import sys
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path

# 国内行情直连，避免走海外代理导致超时或被封
for _k in ("HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"):
    os.environ.pop(_k, None)

_TZ_BJ = timezone(timedelta(hours=8))
_CACHE_PATH = Path(__file__).resolve().parent.parent / "data" / "cache" / "ashare_codes.json"
_CODE_CACHE_TTL_S = 7 * 86400


def _load_name_to_code() -> dict[str, str]:
    """加载 A 股名称→代码映射（7 天磁盘缓存，失败返回空 dict 不阻断主流程）。"""
    try:
        if _CACHE_PATH.exists() and (time.time() - _CACHE_PATH.stat().st_mtime) < _CODE_CACHE_TTL_S:
            data = json.loads(_CACHE_PATH.read_text(encoding="utf-8"))
            if isinstance(data, dict) and data:
                return data
    except Exception:
        pass
    try:
        import akshare as ak
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            df = ak.stock_info_a_code_name()
        mapping = {
            str(row["name"]).replace(" ", ""): str(row["code"]).zfill(6)
            for _, row in df.iterrows()
            if row.get("name") and row.get("code")
        }
        if mapping:
            _CACHE_PATH.parent.mkdir(parents=True, exist_ok=True)
            _CACHE_PATH.write_text(json.dumps(mapping, ensure_ascii=False), encoding="utf-8")
        return mapping
    except Exception:
        return {}


def _safe_float(val) -> float:
    try:
        f = float(val)
        return 0.0 if (f != f) else f
    except Exception:
        return 0.0


def fetch_hot_sectors(top_n: int = 5) -> list[dict]:
    import akshare as ak

    with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
        df = ak.stock_board_industry_summary_ths()
    if df is None or len(df) == 0:
        return []

    df = df.copy()
    df["_chg"] = df["涨跌幅"].map(_safe_float)
    df = df.sort_values("_chg", ascending=False).head(top_n)

    name_to_code = _load_name_to_code()
    sectors = []
    for rank, (_, row) in enumerate(df.iterrows(), start=1):
        name = str(row.get("板块", "")).strip()
        if not name:
            continue
        chg = round(_safe_float(row.get("涨跌幅")), 2)
        leaders = []
        leader_name = str(row.get("领涨股", "")).strip()
        if leader_name and leader_name != "nan":
            clean = leader_name.replace(" ", "")
            leaders.append({
                "code": name_to_code.get(clean, ""),
                "name": leader_name,
                "change_pct": round(_safe_float(row.get("领涨股-涨跌幅")), 2),
            })
        sectors.append({
            "name": name,
            "rank": rank,
            "change_pct": chg,
            "net_inflow": round(_safe_float(row.get("净流入")), 2),
            "leaders": leaders,
        })
    return sectors


def main() -> int:
    parser = argparse.ArgumentParser(description="A股热门板块扫描")
    parser.add_argument("--json-only", action="store_true", help="仅输出 JSON")
    parser.add_argument("--top", type=int, default=5, help="返回前 N 个板块")
    args = parser.parse_args()

    from utils import install_network_timeouts
    install_network_timeouts(15)

    try:
        sectors = fetch_hot_sectors(max(1, args.top))
    except Exception as e:
        print(f"错误: 热门板块拉取失败: {e}", file=sys.stderr)
        return 1

    payload = {
        "type": "hot_sector_report",
        "date": datetime.now(_TZ_BJ).strftime("%Y-%m-%d"),
        "sectors": sectors,
    }
    if args.json_only:
        print(json.dumps(payload, ensure_ascii=False))
        return 0

    lines = [f"🔥 A股热门板块 Top{len(sectors)} ({payload['date']})"]
    for s in sectors:
        lines.append(f"{s['rank']}. {s['name']} ({s['change_pct']:+.2f}%)")
        for l in s["leaders"]:
            code_part = f"[{l['code']}] " if l["code"] else ""
            lines.append(f"   · {code_part}{l['name']} {l['change_pct']:+.2f}%")
    print("\n".join(lines))
    return 0


if __name__ == "__main__":
    sys.exit(main())
