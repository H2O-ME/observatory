#!/usr/bin/env python3
"""从 Python envelope.py 生成 Go 端 golden fixtures（一次性维护工具）。

运行：在仓库根目录 ``python agent-go/tools/gen_fixtures.py``
输出：``agent-go/testdata/envelope_fixtures.json``

权威性：每条用例的 ``expect_ok`` 由 **Python envelope 真实执行结果**决定，
Go 端测试逐条对齐；Go/Python 行为分歧 = 实现 bug，改 Go 不改 fixture。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "agent" / "observatory_agent" / "core"))

from envelope import EnvelopeError, build_uplink_batch, decode, envelope_from_dict  # noqa: E402

MAX = 1024 * 1024

OK = "ok"
ERR = "err"


def classify(fn, *args):
    """执行 Python 端行为，返回 (expect_ok, note)。"""
    try:
        fn(*args)
        return True, ""
    except EnvelopeError as exc:
        return False, str(exc)[:80]
    except Exception as exc:  # noqa: BLE001
        return False, f"non-envelope-error: {exc}"


def env_case(name, raw):
    """decode 用例：Python decode() 的真实成败。"""
    ok, note = classify(decode, raw)
    return {"name": name, "kind": "decode", "input": raw, "expect_ok": ok, "note": note}


def batch_case(name, raw, *, kind):
    """batch 用例：输入是可 JSON 化的对象/数组/字符串，Python 端按真实调用约定执行。"""
    ok, note = classify(lambda: _run_batch(raw, kind))
    return {"name": name, "kind": kind, "input": raw, "expect_ok": ok, "note": note}


def _run_batch(raw, kind):
    if kind == "parse":
        from envelope import parse_downlink_batch

        # 真实调用约定：parse 收 Mapping。字符串形式（含尾随内容用例）先按
        # json.loads 还原；loads 本身失败（尾随内容）即 err。
        payload = json.loads(raw) if isinstance(raw, str) else raw
        return parse_downlink_batch(payload)
    from envelope import envelope_from_dict

    items = [envelope_from_dict(item) for item in raw]
    return build_uplink_batch(items, last_ack_id="")


def mk_env(**over):
    base = {"v": 3, "id": "11111111-2222-4333-8444-555555555555", "t": "ping", "ts_ms": 1730000000000, "body": {"a": 1}}
    base.update(over)
    for key, value in list(base.items()):
        if value is Ellipsis:
            del base[key]
    return base


def big_env():
    payload = "x" * (MAX + 64 * 1024)
    return mk_env(t="heartbeat", body={"blob": payload})


def main() -> int:
    cases = []
    ok_body = {"a": 1}

    # -- decode 用例 ---------------------------------------------------------
    cases.append(env_case("valid_normal", json.dumps(mk_env(), ensure_ascii=False)))
    cases.append(env_case("valid_empty_body", json.dumps(mk_env(body=...))))
    cases.append(env_case("valid_null_body", json.dumps(mk_env(body=None))))
    cases.append(env_case("valid_unknown_type", json.dumps(mk_env(t="future_thing"))))
    cases.append(env_case("valid_unicode", json.dumps(mk_env(body={"名": "值", "emoji": "🤖", "s": "line\nbreak"}), ensure_ascii=False)))
    cases.append(env_case("valid_zero_ts", json.dumps(mk_env(ts_ms=0))))
    cases.append(env_case("valid_max_int_ts", json.dumps(mk_env(ts_ms=9007199254740992))))
    cases.append(env_case("missing_id", json.dumps(mk_env(id=...))))
    cases.append(env_case("missing_t", json.dumps(mk_env(t=...))))
    cases.append(env_case("missing_ts", json.dumps(mk_env(ts_ms=...))))
    cases.append(env_case("missing_v", json.dumps(mk_env(v=...))))
    cases.append(env_case("wrong_version", json.dumps(mk_env(v=2))))
    cases.append(env_case("version_bool", json.dumps(mk_env(v=True))))
    cases.append(env_case("version_float", json.dumps(mk_env(v=3.0))))
    cases.append(env_case("version_string", json.dumps(mk_env(v="3"))))
    cases.append(env_case("id_empty", json.dumps(mk_env(id=""))))
    cases.append(env_case("id_whitespace", json.dumps(mk_env(id="   "))))
    cases.append(env_case("id_number", json.dumps(mk_env(id=123))))
    cases.append(env_case("ts_negative", json.dumps(mk_env(ts_ms=-1))))
    cases.append(env_case("ts_float", json.dumps(mk_env(ts_ms=1.5))))
    cases_append_bool_ts = env_case("ts_bool", json.dumps(mk_env(ts_ms=True)))
    cases.append(cases_append_bool_ts)
    cases.append(env_case("ts_string", json.dumps(mk_env(ts_ms="1730000000000"))))
    cases.append(env_case("body_array", json.dumps(mk_env(body=[1, 2]))))
    cases.append(env_case("body_string", json.dumps(mk_env(body="oops"))))
    cases.append(env_case("not_json", "this is not json"))
    cases.append(env_case("empty_input", ""))
    cases.append(env_case("array_input", json.dumps([1, 2, 3])))
    cases.append(env_case("null_input", "null"))

    # encode 超限：decode 成功、encode 必须失败（大小校验在编码侧）
    cases.append(env_case("decode_oversized_ok", json.dumps(big_env(), ensure_ascii=False)))

    # 键序乱序 + 重复键（json loads 后者胜）
    cases.append(env_case("reordered_keys", '{"ts_ms":1730000000000,"t":"ping","id":"11111111-2222-4333-8444-555555555555","v":3,"body":{}}'))
    cases.append(env_case("duplicate_id_key", '{"v":3,"id":"aaa","id":"11111111-2222-4333-8444-555555555555","t":"ping","ts_ms":1730000000000,"body":{}}'))

    # -- encode 用例（Python encode 成败） -----------------------------------
    encode_cases = []
    big = mk_env(t="heartbeat", body={"blob": "x" * (MAX + 64 * 1024)})
    try:
        from envelope import encode, new_envelope

        encode(envelope_from_dict(big))
        encode_ok = True
    except EnvelopeError:
        encode_ok = False
    encode_cases.append({"name": "encode_oversized", "expect_ok": encode_ok})
    encode_cases.append({"name": "encode_normal", "expect_ok": True})

    # -- 批次用例 -------------------------------------------------------------
    batches = []
    env64 = [mk_env(id=f"{i:08x}-2222-4333-8444-555555555555", t="pong", ts_ms=1, body={}) for i in range(64)]
    env65 = env64 + [mk_env(id="deadbeef-2222-4333-8444-555555555555", t="pong", ts_ms=1, body={})]

    batches.append(batch_case("build_64_ok", env64, kind="build"))
    batches.append(batch_case("build_65_rejected", env65, kind="build"))
    batches.append(
        batch_case(
            "parse_ok_defaults",
            json.dumps({"v": 3, "items": [mk_env(t="welcome", body={"server_time_ms": 5})]}),
            kind="parse",
        )
    )
    batches.append(batch_case("parse_missing_v_ok", json.dumps({"items": []}), kind="parse"))
    batches.append(batch_case("parse_wrong_v", json.dumps({"v": 4, "items": []}), kind="parse"))
    batches.append(
        batch_case("parse_uplink_type_rejected", json.dumps({"v": 3, "items": [mk_env(t="heartbeat")]}), kind="parse")
    )
    batches.append(batch_case("parse_unknown_type_ok", json.dumps({"v": 3, "items": [mk_env(t="future_thing")]}), kind="parse"))
    batches.append(batch_case("parse_bad_item", json.dumps({"v": 3, "items": [42]}), kind="parse"))
    batches.append(batch_case("parse_items_null_ok", json.dumps({"v": 3, "items": None}), kind="parse"))
    batches.append(batch_case("parse_ack_non_string_ok", json.dumps({"v": 3, "items": [], "ack_id": 42, "server_time_ms": -5}), kind="parse"))
    batches.append(batch_case("parse_trailing_content", json.dumps({"v": 3, "items": []}) + " trailing", kind="parse"))

    fixtures = {
        "comment": "由 agent-go/tools/gen_fixtures.py 从 Python envelope.py 真实执行结果生成；勿手改",
        "cases": cases,
        "encode_cases": encode_cases,
        "batches": batches,
    }
    out = ROOT / "agent-go" / "testdata" / "envelope_fixtures.json"
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(json.dumps(fixtures, ensure_ascii=False, indent=1), encoding="utf-8")
    print(f"written {out} ({len(cases)} decode cases, {len(batches)} batch cases)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
