#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
WeKnora wiki 恢复脚本(单线程逐篇处理).

恢复三类文档:
  failed    — 解析完成但最新 attempt 的 postprocess.wiki span 终态为 failed
  nospan    — 解析完成但最新 attempt 没有 postprocess.wiki span(旧 attempt 可能已有页面,
              reparse 后未刷新)
  cancelled — 解析被取消(parse_status='cancelled'),通过 reparse 重新进入处理流水线

恢复方式: 逐篇调 POST /api/v1/knowledge/{id}/reparse,重跑完整流水线,
解析完成后 wiki 摄取阶段自动执行.每次只触发一篇,等它的新 postprocess.wiki span
到达终态后才处理下一篇.进度实时显示当前文档、剩余数量与预计剩余时间.

注: 若部署版本含 POST /knowledgebase/{kb}/wiki/retry(仅重跑 wiki,不重新解析),
可改用该接口降低成本; 2026-12-03 部署版没有该路由,因此默认用 reparse.

用法(在部署机 ai@192.168.1.40 上运行):
  python3 wiki_recover.py --email liuliu@qctc.com.cn --password '***'
  python3 wiki_recover.py --dry-run                  # 只列出待处理文档,不触发
  python3 wiki_recover.py --from 57                  # 从第 57 篇继续(中断续跑)
  python3 wiki_recover.py --only failed              # 只跑 failed 桶
  python3 wiki_recover.py --only cancelled           # 只跑 cancelled 桶
  python3 wiki_recover.py --limit 10                 # 本次最多处理 10 篇
"""

import argparse
import base64
import csv
import datetime as dt
import io
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.request

KB_DEFAULT = "26548c6a-460a-4c44-99b3-a55a77ed8e9f"
PG_CONTAINER = "WeKnora-postgres"
PG_USER = "postgres"
PG_DB = "WeKnora"
API_BASE = "http://localhost:8800/api/v1"
TERMINAL = {"done", "failed", "skipped", "cancelled"}

sys.stdout.reconfigure(encoding="utf-8", errors="replace")
sys.stderr.reconfigure(encoding="utf-8", errors="replace")

# ---------- DB ----------

def psql_one(sql: str) -> str:
    """单值查询,返回去空白后的第一行."""
    out = subprocess.run(
        ["docker", "exec", PG_CONTAINER, "psql", "-U", PG_USER, "-d", PG_DB,
         "-tAc", sql],
        capture_output=True, text=True, timeout=60,
    )
    if out.returncode != 0:
        raise RuntimeError("psql failed: %s" % out.stderr.strip())
    return out.stdout.strip()


def psql_rows(sql: str):
    """多行查询,返回 csv 解析后的行列表(含表头)."""
    out = subprocess.run(
        ["docker", "exec", PG_CONTAINER, "psql", "-U", PG_USER, "-d", PG_DB,
         "--csv", "-c", sql],
        capture_output=True, text=True, timeout=120,
    )
    if out.returncode != 0:
        raise RuntimeError("psql failed: %s" % out.stderr.strip())
    return list(csv.DictReader(io.StringIO(out.stdout)))

# ---------- 待处理清单 ----------

FAILED_SQL = """
WITH docs AS (
  SELECT id, title FROM knowledges
  WHERE knowledge_base_id='{kb}' AND deleted_at IS NULL AND parse_status='completed'
),
maxatt AS (
  SELECT s.knowledge_id, MAX(s.attempt) AS max_attempt
  FROM knowledge_processing_spans s
  WHERE s.knowledge_id IN (SELECT id FROM docs)
  GROUP BY s.knowledge_id
),
finalspan AS (
  SELECT DISTINCT ON (s.knowledge_id)
         s.knowledge_id, s.attempt, s.status
  FROM knowledge_processing_spans s
  JOIN maxatt m ON m.knowledge_id=s.knowledge_id AND m.max_attempt=s.attempt
  WHERE s.name='postprocess.wiki'
  ORDER BY s.knowledge_id, s.id DESC
)
SELECT d.id, d.title, f.attempt AS prev_attempt
FROM finalspan f JOIN docs d ON d.id=f.knowledge_id
WHERE f.status='failed'
ORDER BY f.attempt DESC, d.title
"""

NOSPAN_SQL = """
WITH docs AS (
  SELECT id, title FROM knowledges
  WHERE knowledge_base_id='{kb}' AND deleted_at IS NULL AND parse_status='completed'
),
maxatt AS (
  SELECT s.knowledge_id, MAX(s.attempt) AS max_attempt
  FROM knowledge_processing_spans s
  WHERE s.knowledge_id IN (SELECT id FROM docs)
  GROUP BY s.knowledge_id
),
finalspan AS (
  SELECT DISTINCT ON (s.knowledge_id)
         s.knowledge_id, s.attempt, s.status
  FROM knowledge_processing_spans s
  JOIN maxatt m ON m.knowledge_id=s.knowledge_id AND m.max_attempt=s.attempt
  WHERE s.name='postprocess.wiki'
  ORDER BY s.knowledge_id, s.id DESC
)
SELECT d.id, d.title, COALESCE(m.max_attempt, 0) AS prev_attempt
FROM docs d
JOIN maxatt m ON m.knowledge_id=d.id
LEFT JOIN finalspan f ON f.knowledge_id=d.id
WHERE f.knowledge_id IS NULL
ORDER BY d.title
"""


CANCELLED_SQL = """
WITH docs AS (
  SELECT id, title FROM knowledges
  WHERE knowledge_base_id='{kb}' AND deleted_at IS NULL AND parse_status='cancelled'
),
maxatt AS (
  SELECT s.knowledge_id, MAX(s.attempt) AS max_attempt
  FROM knowledge_processing_spans s
  WHERE s.knowledge_id IN (SELECT id FROM docs)
  GROUP BY s.knowledge_id
)
SELECT d.id, d.title, COALESCE(m.max_attempt, 0) AS prev_attempt
FROM docs d
LEFT JOIN maxatt m ON m.knowledge_id=d.id
ORDER BY d.title
"""


def build_lists(kb: str):
    failed = psql_rows(FAILED_SQL.format(kb=kb))
    nospan = psql_rows(NOSPAN_SQL.format(kb=kb))
    cancelled = psql_rows(CANCELLED_SQL.format(kb=kb))
    return failed, nospan, cancelled

# ---------- API ----------

def api(token: str, method: str, path: str, body=None, timeout=30):
    req = urllib.request.Request(API_BASE + path, method=method)
    req.add_header("Authorization", "Bearer " + token)
    req.add_header("Content-Type", "application/json")
    data = None
    if body is not None:
        data = json.dumps(body).encode()
    try:
        with urllib.request.urlopen(req, data=data, timeout=timeout) as resp:
            return resp.status, json.loads(resp.read().decode() or "{}")
    except urllib.error.HTTPError as e:
        try:
            return e.code, json.loads(e.read().decode() or "{}")
        except Exception:
            return e.code, {}


def login(email: str, password: str) -> str:
    status, body = api("", "POST", "/auth/login",
                       {"email": email, "password": password})
    if status != 200:
        raise RuntimeError("登录失败 HTTP %d: %s" % (status, body.get("error", body)))

    def find_token(obj):
        if isinstance(obj, dict):
            for k, v in obj.items():
                if k == "token" and isinstance(v, str) and v.count(".") == 2:
                    return v
            for v in obj.values():
                t = find_token(v)
                if t:
                    return t
        elif isinstance(obj, list):
            for v in obj:
                t = find_token(v)
                if t:
                    return t
        return None

    tok = find_token(body)
    if not tok:
        raise RuntimeError("登录响应中未找到 token: %s" % json.dumps(body)[:300])
    return tok

# ---------- 触发与轮询 ----------

def trigger_reparse(token: str, kid: str):
    """逐篇重新解析,解析完成后 wiki 摄取阶段自动执行."""
    return api(token, "POST", "/knowledge/%s/reparse" % kid, None)


def baseline_span_id(kid: str) -> int:
    v = psql_one(
        "SELECT COALESCE(MAX(id), 0) FROM knowledge_processing_spans "
        "WHERE knowledge_id='%s' AND name='postprocess.wiki'" % kid
    )
    return int(v or 0)


def poll_doc(kid: str, baseline: int, timeout_s: int, poll_s: int, quiet_s: int):
    """等待该文档出现新的终态 postprocess.wiki span. 返回 (status, error_code, waited).

    批内重试会连续开新 span,所以要求终态后 quiet_s 秒内无新 span 才算稳定.
    """
    start = time.time()
    last_new_at = time.time()
    seen_id = None
    last_st = ""
    while time.time() - start < timeout_s:
        rows = psql_rows(
            "SELECT id, status, error_code FROM knowledge_processing_spans "
            "WHERE knowledge_id='%s' AND name='postprocess.wiki' AND id > %d "
            "ORDER BY id DESC LIMIT 1" % (kid, baseline)
        )
        if rows:
            rid, st, ec = int(rows[0]["id"]), rows[0]["status"], rows[0]["error_code"] or ""
            last_st = st
            if rid != seen_id:
                seen_id = rid
                last_new_at = time.time()
            if st in TERMINAL and time.time() - last_new_at >= quiet_s:
                return st, ec, time.time() - start
        time.sleep(poll_s)
        sys.stdout.write("\r    等待 worker 处理… %3ds (%s)" % (int(time.time() - start), last_st))
        sys.stdout.flush()
    sys.stdout.write("\r" + " " * 48 + "\r")
    return "timeout", last_st, time.time() - start

# ---------- 主流程 ----------

def fmt_eta(secs: float) -> str:
    secs = int(secs)
    return "%02d:%02d:%02d" % (secs // 3600, secs % 3600 // 60, secs % 60)


def main():
    ap = argparse.ArgumentParser(description="WeKnora wiki 逐篇恢复脚本")
    ap.add_argument("--kb-id", default=KB_DEFAULT)
    ap.add_argument("--email", default=os.environ.get("WEKNORA_EMAIL", ""))
    ap.add_argument("--password", default=os.environ.get("WEKNORA_PASSWORD", ""))
    ap.add_argument("--token", default="", help="已有 JWT,跳过登录")
    ap.add_argument("--only", choices=["failed", "nospan", "cancelled", "all"],
                    default="all")
    ap.add_argument("--from", dest="start_from", default="",
                    help="从第 N 篇(1-based)或 knowledge_id 前缀开始")
    ap.add_argument("--limit", type=int, default=0, help="本次最多处理多少篇")
    ap.add_argument("--timeout-per-doc", type=int, default=3600,
                    help="单篇最长等待秒数;部署版 wiki 看门狗为 1 小时,慢文档可能跑满")
    ap.add_argument("--poll-interval", type=int, default=5)
    ap.add_argument("--quiet-window", type=int, default=25,
                    help="span 状态稳定多少秒才判定完成(批内重试会连续开新 span)")
    ap.add_argument("--dry-run", action="store_true")
    args = ap.parse_args()

    kb = args.kb_id
    tenant = int(psql_one(
        "SELECT tenant_id FROM knowledge_bases WHERE id='%s'" % kb) or 0)
    if tenant == 0:
        sys.exit("找不到知识库 %s" % kb)

    failed, nospan, cancelled = build_lists(kb)
    print("知识库 %s (tenant %d)" % (kb, tenant))
    print("  failed(最新 attempt wiki 失败): %d 篇" % len(failed))
    print("  nospan(最新 attempt 无 wiki span): %d 篇" % len(nospan))
    print("  cancelled(解析已取消): %d 篇" % len(cancelled))

    work = []
    if args.only in ("failed", "all"):
        work += [("failed", r) for r in failed]
    if args.only in ("nospan", "all"):
        work += [("nospan", r) for r in nospan]
    if args.only in ("cancelled", "all"):
        work += [("cancelled", r) for r in cancelled]

    if args.start_from:
        s = args.start_from
        if s.isdigit() and int(s) >= 1:
            work = work[int(s) - 1:]
        else:
            idx = next((i for i, (_, r) in enumerate(work)
                        if r["id"].startswith(s)), None)
            if idx is None:
                sys.exit("--from 前缀在待处理列表中找不到: %s" % s)
            work = work[idx:]

    if args.limit > 0:
        work = work[:args.limit]

    total = len(work)
    print("本次待处理: %d 篇" % total)
    for i, (bucket, r) in enumerate(work, 1):
        print("  %3d. [%s] %s" % (i, bucket, (r["title"] or "")[:60]))
    if args.dry_run:
        print("dry-run 结束,未触发任何处理.")
        return
    if total == 0:
        return

    # 单实例锁
    lock_path = "/tmp/wiki_recover_%s.lock" % kb[:8]
    try:
        fd = os.open(lock_path, os.O_CREAT | os.O_EXCL | os.O_WRONLY)
        os.write(fd, str(os.getpid()).encode())
        os.close(fd)
    except FileExistsError:
        sys.exit("已有实例在运行(锁文件 %s)。确认无并发后删除它再试." % lock_path)

    token = args.token
    if not token:
        if not args.email or not args.password:
            sys.exit("需要 --email/--password(或环境变量 WEKNORA_EMAIL/WEKNORA_PASSWORD),或 --token")
        token = login(args.email, args.password)
        print("登录成功.")

    stamp = dt.datetime.now().strftime("%Y%m%d-%H%M%S")
    csv_path = "/home/ai/weknora/wiki_recover_results_%s.csv" % stamp
    results = []
    ok = fail = 0
    durations = []
    print("-" * 72)

    try:
        for i, (bucket, r) in enumerate(work, 1):
            kid, title = r["id"], r["title"] or ""
            remain = total - i
            eta = ""
            if durations:
                eta = ", 预计剩余 %s" % fmt_eta(
                    sum(durations) / len(durations) * (remain + 1))
            print("[%3d/%3d] (%s) %s" % (i, total, bucket, title[:70]))
            print("          doc=%s 剩余 %d 篇%s" % (kid[:8], remain, eta))

            baseline = baseline_span_id(kid)
            t0 = time.time()
            try:
                status, body = trigger_reparse(token, kid)
                if status != 200:
                    raise RuntimeError("reparse 接口 HTTP %d: %s"
                                       % (status, json.dumps(body)[:200]))
            except Exception as e:
                print("          ✗ 触发失败: %s" % e)
                results.append([bucket, kid, title, r["prev_attempt"],
                                "trigger_error", str(e)[:120],
                                0, dt.datetime.now().isoformat(timespec="seconds")])
                fail += 1
                continue

            st, ec, waited = poll_doc(kid, baseline, args.timeout_per_doc,
                                      args.poll_interval, args.quiet_window)
            dur = time.time() - t0
            durations.append(waited)
            if st == "done":
                mark = "✓ done"
                ok += 1
            elif st == "timeout":
                mark = "⏱ 超时(>=%ds)%s,后台可能仍在跑,请稍后检查" % (
                    args.timeout_per_doc, "(最后状态 %s)" % ec if ec else "")
                fail += 1
            else:
                mark = "✗ %s%s" % (st, (" / " + ec) if ec else "")
                fail += 1
            print("\r          %s  (耗时 %ds)" % (mark, int(dur)))
            results.append([bucket, kid, title, r["prev_attempt"], st, ec,
                            int(dur), dt.datetime.now().isoformat(timespec="seconds")])
    finally:
        try:
            os.unlink(lock_path)
        except OSError:
            pass

    with open(csv_path, "w", newline="", encoding="utf-8") as f:
        w = csv.writer(f)
        w.writerow(["bucket", "knowledge_id", "title", "prev_attempt",
                    "result", "error_code", "duration_s", "finished_at"])
        w.writerows(results)

    print("-" * 72)
    print("结束: 成功 %d / 失败或异常 %d,共 %d 篇" % (ok, fail, total))
    print("明细: %s" % csv_path)
    still = [r for r in results if r[4] not in ("done",)]
    if still:
        print("以下 %d 篇未成功,可用 --from <序号或id前缀> 重跑:" % len(still))
        for r in still[:20]:
            print("  [%s] %s %s" % (r[0], r[1][:8], (r[2] or "")[:50]))


if __name__ == "__main__":
    main()
