#!/usr/bin/env python3
"""A股市场情绪与总览（轻量化重构版）。

数据源（全部国内直连，避开易超时的 Eastmoney push2 全市场接口）：
  - 主要指数与两市成交额：新浪 `stock_zh_index_spot_sina` (~1.2s)
  - 市场涨跌家数：同花顺行业汇总 `stock_board_industry_summary_ths` (~0.5s)
  - 涨停/跌停/炸板：东财池接口 `stock_zt_pool_{em,dtgc_em,zbgc_em}` (~0.5s)

契约（供 internal/source/market_briefing_ashare.go 调用）：
  python3 scripts/market_sentiment.py --json-only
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
_VOL_CACHE = Path(__file__).resolve().parent.parent / "data" / "cache" / "sentiment_volume.json"

_INDEX_SPEC = [
    ("sh000001", "上证指数"),
    ("sz399001", "深证成指"),
    ("sz399006", "创业板指"),
    ("sh000688", "科创50"),
    ("sh000300", "沪深300"),
]


def _safe_float(val) -> float:
    try:
        f = float(val)
        return 0.0 if (f != f) else f
    except Exception:
        return 0.0


def _safe_int(val) -> int:
    return int(round(_safe_float(val)))


def _fetch_indices_and_volume(ak):
    with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
        df = ak.stock_zh_index_spot_sina()
    if df is None or len(df) == 0:
        return [], 0.0
    by_code = {str(r["代码"]): r for _, r in df.iterrows()}
    indices = []
    for code, label in _INDEX_SPEC:
        row = by_code.get(code)
        if row is None:
            continue
        indices.append({
            "name": label,
            "close": round(_safe_float(row.get("最新价")), 2),
            "change_pct": round(_safe_float(row.get("涨跌幅")), 2),
        })
    sh_vol = _safe_float(by_code.get("sh000001", {}).get("成交额")) / 1e8 if "sh000001" in by_code else 0.0
    sz_vol = _safe_float(by_code.get("sz399001", {}).get("成交额")) / 1e8 if "sz399001" in by_code else 0.0
    return indices, round(sh_vol + sz_vol, 2)


def _volume_change_pct(today_str: str, total_yi: float) -> float:
    if total_yi <= 0:
        return 0.0
    history: dict[str, float] = {}
    try:
        if _VOL_CACHE.exists():
            raw = json.loads(_VOL_CACHE.read_text(encoding="utf-8"))
            if isinstance(raw, dict):
                history = {str(k): _safe_float(v) for k, v in raw.items()}
    except Exception:
        pass
    prev_dates = sorted(d for d in history if d < today_str and history[d] > 0)
    chg = 0.0
    if prev_dates:
        prev = history[prev_dates[-1]]
        chg = round((total_yi - prev) / prev * 100.0, 2)
    history[today_str] = total_yi
    # 仅保留最近 10 个交易日
    trimmed = dict(sorted(history.items())[-10:])
    try:
        _VOL_CACHE.parent.mkdir(parents=True, exist_ok=True)
        _VOL_CACHE.write_text(json.dumps(trimmed, ensure_ascii=False), encoding="utf-8")
    except Exception:
        pass
    return chg


def _fetch_breadth(ak) -> tuple[int, int]:
    try:
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            df = ak.stock_board_industry_summary_ths()
        if df is None or len(df) == 0:
            return 0, 0
        up = _safe_int(df["上涨家数"].map(_safe_float).sum())
        down = _safe_int(df["下跌家数"].map(_safe_float).sum())
        return up, down
    except Exception:
        return 0, 0


def _fetch_limits(ak) -> tuple[int, int, float]:
    now = datetime.now(_TZ_BJ)
    # 盘前/周末回退最近有数据的日期（最多查 4 天）
    for delta in range(0, 4):
        d = (now - timedelta(days=delta)).strftime("%Y%m%d")
        try:
            with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                zt_df = ak.stock_zt_pool_em(date=d)
            if zt_df is not None and len(zt_df) > 0:
                zt = len(zt_df)
                dt = 0
                zb = 0
                try:
                    with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                        dt_df = ak.stock_zt_pool_dtgc_em(date=d)
                    dt = len(dt_df) if dt_df is not None else 0
                except Exception:
                    pass
                try:
                    with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                        zb_df = ak.stock_zt_pool_zbgc_em(date=d)
                    zb = len(zb_df) if zb_df is not None else 0
                except Exception:
                    pass
                zb_rate = round(zb / (zt + zb) * 100.0, 1) if (zt + zb) > 0 else 0.0
                return zt, dt, zb_rate
        except Exception:
            continue
    return 0, 0, 0.0


def _score_sentiment(up: int, down: int, zt: int, dt: int, zb_rate: float) -> tuple[float, str]:
    breadth_ratio = up / (up + down) if (up + down) > 0 else 0.5
    score = 50.0 + (breadth_ratio - 0.5) * 60.0
    score += min(zt, 120) * 0.15 - min(dt, 60) * 0.35
    score -= max(0.0, zb_rate - 25.0) * 0.25
    score = round(max(0.0, min(100.0, score)), 1)
    if score >= 75:
        level = "亢奋"
    elif score >= 60:
        level = "活跃"
    elif score >= 45:
        level = "中性"
    elif score >= 30:
        level = "偏冷"
    else:
        level = "冰点"
    return score, level


def main() -> int:
    parser = argparse.ArgumentParser(description="A股市场情绪总览")
    parser.add_argument("--json-only", action="store_true", help="仅输出 JSON")
    args = parser.parse_args()

    import akshare as ak
    from utils import install_network_timeouts
    install_network_timeouts(15)

    today_str = datetime.now(_TZ_BJ).strftime("%Y-%m-%d")
    indices, total_vol = _fetch_indices_and_volume(ak)
    vol_chg = _volume_change_pct(today_str, total_vol)
    up, down = _fetch_breadth(ak)
    zt, dt, zb_rate = _fetch_limits(ak)
    score, level = _score_sentiment(up, down, zt, dt, zb_rate)

    payload = {
        "type": "market_sentiment_report",
        "date": today_str,
        "indices": indices,
        "breadth": {"up_count": up, "down_count": down},
        "limits": {"limit_up": zt, "limit_down": dt, "broken_ratio": zb_rate},
        "volume": {"total": total_vol, "change_pct": vol_chg},
        "sentiment": {"score": score, "level": level},
    }
    if args.json_only:
        print(json.dumps(payload, ensure_ascii=False))
        return 0

    idx_str = " / ".join(f"{i['name']} {i['change_pct']:+.2f}%" for i in indices)
    print(f"📊 A股情绪总览 ({today_str})\n指数: {idx_str}\n涨跌: {up}/{down} | 涨停 {zt} / 跌停 {dt} | 炸板 {zb_rate}%\n成交额: {total_vol:.0f}亿 ({vol_chg:+.1f}%)\n情绪: {level} ({score})")
    return 0


if __name__ == "__main__":
    sys.exit(main())
