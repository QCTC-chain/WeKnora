#!/usr/bin/env python3
"""列出指定知识库的辅助召回问题（chunk.metadata.generated_questions）。

仅依赖 Python 标准库。

用法示例:
    export WEKNORA_BASE_URL=http://192.168.1.170:8800
    export WEKNORA_API_KEY=sk-xxxx          # 或 export WEKNORA_JWT=<登录token>
    python3 scripts/list_kb_generated_questions.py <知识库ID>
    python3 scripts/list_kb_generated_questions.py <知识库ID> --format json
    python3 scripts/list_kb_generated_questions.py <知识库ID> --format tsv --current-only

对应后端接口:
    GET /api/v1/knowledge-bases/{kb_id}/knowledge?page=&page_size=
    GET /api/v1/chunks/{knowledge_id}?page=&page_size=&chunk_type=text
"""

import argparse
import csv
import json
import os
import ssl
import sys
import urllib.error
import urllib.parse
import urllib.request

DEFAULT_BASE_URL = "http://192.168.1.170:8800"
PAGE_SIZE = 100


class APIError(Exception):
    """WeKnora API 调用失败。"""


class Client:
    """极简 WeKnora API 客户端（标准库实现）。"""

    def __init__(self, base_url, api_key=None, token=None, timeout=60, verify=True):
        self.base = base_url.rstrip("/")
        self.timeout = timeout
        self.verify = verify
        self.headers = {"Accept": "application/json"}
        if api_key:
            self.headers["X-API-Key"] = api_key
        elif token:
            self.headers["Authorization"] = f"Bearer {token}"

    def get(self, path, params=None):
        url = f"{self.base}{path}"
        if params:
            url += "?" + urllib.parse.urlencode(params, doseq=True)
        req = urllib.request.Request(url, method="GET", headers=self.headers)
        ctx = None
        if url.startswith("https"):
            ctx = ssl.create_default_context()
            if not self.verify:
                ctx.check_hostname = False
                ctx.verify_mode = ssl.CERT_NONE
        try:
            resp = urllib.request.urlopen(req, timeout=self.timeout, context=ctx)
        except urllib.error.HTTPError as e:
            detail = ""
            try:
                detail = e.read().decode("utf-8", "replace")[:500]
            except Exception:
                pass
            hint = ""
            if e.code in (401, 403):
                hint = "（请检查 --api-key/--token 以及该凭据是否有该知识库的读取权限）"
            raise APIError(f"GET {path} -> HTTP {e.code}{hint}: {detail}") from e
        except urllib.error.URLError as e:
            raise APIError(f"GET {path} 连接失败: {e.reason}") from e
        payload = resp.read().decode("utf-8", "replace")
        if not payload:
            return {}
        try:
            return json.loads(payload)
        except json.JSONDecodeError as e:
            raise APIError(f"GET {path} 返回非 JSON: {payload[:200]}") from e


def iter_knowledges(client, kb_id):
    """分页遍历知识库下的文档。"""
    page = 1
    seen = 0
    while True:
        payload = client.get(
            f"/api/v1/knowledge-bases/{kb_id}/knowledge",
            {"page": page, "page_size": PAGE_SIZE},
        )
        if payload.get("success") is False:
            raise APIError(f"获取文档列表失败: {json.dumps(payload, ensure_ascii=False)[:300]}")
        items = payload.get("data") or []
        if not items:
            return
        for item in items:
            seen += 1
            yield item
        total = int(payload.get("total") or 0)
        if len(items) < PAGE_SIZE or (total and seen >= total):
            return
        page += 1


def iter_chunks(client, knowledge_id):
    """分页遍历文档的正文分块（辅助召回问题只生成在 text 分块上）。"""
    page = 1
    seen = 0
    while True:
        payload = client.get(
            f"/api/v1/chunks/{knowledge_id}",
            {"page": page, "page_size": PAGE_SIZE, "chunk_type": "text"},
        )
        if payload.get("success") is False:
            raise APIError(
                f"获取分块失败 knowledge_id={knowledge_id}: "
                f"{json.dumps(payload, ensure_ascii=False)[:300]}"
            )
        chunks = payload.get("data") or []
        if not chunks:
            return
        for chunk in chunks:
            seen += 1
            yield chunk
        total = int(payload.get("total") or 0)
        if len(chunks) < PAGE_SIZE or (total and seen >= total):
            return
        page += 1


def parse_chunk_metadata(chunk):
    raw = chunk.get("metadata")
    if isinstance(raw, dict):
        return raw
    if isinstance(raw, str) and raw.strip():
        try:
            parsed = json.loads(raw)
            return parsed if isinstance(parsed, dict) else {}
        except json.JSONDecodeError:
            return {}
    return {}


def extract_rows(kb_id, kb_item, chunk):
    """从一个分块提取辅助召回问题，并标记其是否已随分块编辑过期。"""
    metadata = parse_chunk_metadata(chunk)
    raw_questions = metadata.get("generated_questions") or []
    if not isinstance(raw_questions, list):
        return []

    chunk_rev = int(chunk.get("content_revision") or 0)
    fallback_rev = int(metadata.get("generated_questions_revision") or 0)
    knowledge_id = kb_item.get("id") or kb_item.get("ID") or chunk.get("knowledge_id")
    title = (
        kb_item.get("title")
        or kb_item.get("Title")
        or kb_item.get("file_name")
        or kb_item.get("FileName")
        or ""
    )
    chunk_id = chunk.get("id") or chunk.get("ID") or ""

    rows = []
    for index, raw in enumerate(raw_questions):
        if isinstance(raw, str):
            question = raw
            question_id = f"legacy-{index}"
            q_rev = fallback_rev
        elif isinstance(raw, dict):
            question = str(raw.get("question") or "")
            question_id = str(raw.get("id") or f"legacy-{index}")
            raw_rev = raw.get("content_revision")
            q_rev = int(raw_rev) if raw_rev is not None else fallback_rev
        else:
            continue
        if not question.strip():
            continue
        rows.append(
            {
                "knowledge_base_id": kb_id,
                "knowledge_id": knowledge_id,
                "knowledge_title": title,
                "chunk_id": chunk_id,
                "chunk_index": chunk.get("chunk_index"),
                "chunk_enabled": chunk.get("is_enabled"),
                "chunk_index_status": chunk.get("index_status"),
                "chunk_content_revision": chunk_rev,
                "question_id": question_id,
                "question": question,
                "question_revision": q_rev,
                "stale": q_rev != chunk_rev,
            }
        )
    return rows


def write_table(rows, out):
    headers = ["#", "DOCUMENT", "CHUNK_ID", "QUESTION_ID", "QUESTION", "STALE"]
    printable = []
    for i, row in enumerate(rows, 1):
        question = " ".join(row["question"].split())
        printable.append(
            [
                str(i),
                row["knowledge_title"] or row["knowledge_id"] or "",
                row["chunk_id"] or "",
                row["question_id"] or "",
                question,
                "true" if row["stale"] else "false",
            ]
        )
    widths = [len(h) for h in headers]
    for line in printable:
        for i, value in enumerate(line):
            widths[i] = max(widths[i], len(value))

    def fmt(values):
        return "  ".join(v.ljust(widths[i]) for i, v in enumerate(values)).rstrip()

    out.write(fmt(headers) + "\n")
    for line in printable:
        out.write(fmt(line) + "\n")


def write_tsv(rows, out):
    headers = [
        "knowledge_id",
        "knowledge_title",
        "chunk_id",
        "chunk_index",
        "chunk_enabled",
        "question_id",
        "question",
        "stale",
    ]
    writer = csv.writer(out, delimiter="\t", lineterminator="\n")
    writer.writerow(headers)
    for row in rows:
        writer.writerow([row.get(h, "") for h in headers])


def write_csv(rows, out):
    headers = [
        "knowledge_id",
        "knowledge_title",
        "chunk_id",
        "chunk_index",
        "chunk_enabled",
        "question_id",
        "question",
        "stale",
    ]
    writer = csv.writer(out, lineterminator="\n")
    writer.writerow(headers)
    for row in rows:
        writer.writerow([row.get(h, "") for h in headers])


def main():
    parser = argparse.ArgumentParser(
        description="列出指定 WeKnora 知识库生成的辅助召回问题",
        formatter_class=argparse.ArgumentDefaultsHelpFormatter,
    )
    parser.add_argument("kb_id", help="知识库 ID")
    parser.add_argument(
        "--base-url",
        default=os.environ.get("WEKNORA_BASE_URL", DEFAULT_BASE_URL),
        help="WeKnora 服务地址（或环境变量 WEKNORA_BASE_URL）",
    )
    auth = parser.add_mutually_exclusive_group()
    auth.add_argument(
        "--api-key",
        default=os.environ.get("WEKNORA_API_KEY"),
        help="API Key（或环境变量 WEKNORA_API_KEY）",
    )
    auth.add_argument(
        "--token",
        default=os.environ.get("WEKNORA_JWT") or os.environ.get("WEKNORA_TOKEN"),
        help="登录 JWT（或环境变量 WEKNORA_JWT / WEKNORA_TOKEN）",
    )
    parser.add_argument(
        "--format",
        choices=["table", "tsv", "csv", "json"],
        default="table",
        help="输出格式",
    )
    parser.add_argument("--output", default=None, help="写入文件而不是 stdout")
    parser.add_argument(
        "--knowledge-id",
        action="append",
        default=[],
        help="仅列出指定文档 ID（可重复）",
    )
    parser.add_argument(
        "--current-only",
        action="store_true",
        help="只列出未过期的辅助召回问题",
    )
    parser.add_argument(
        "--dedupe",
        action="store_true",
        help="按问题文本跨分块去重（忽略大小写和首尾空白）",
    )
    parser.add_argument("--timeout", type=int, default=60, help="HTTP 请求超时（秒）")
    parser.add_argument("--insecure", action="store_true", help="跳过 HTTPS 证书校验")
    parser.add_argument("--quiet", action="store_true", help="不打印统计信息到 stderr")
    args = parser.parse_args()

    if not args.api_key and not args.token:
        print(
            "错误: 请通过 --api-key/--token 或环境变量 WEKNORA_API_KEY/WEKNORA_JWT 提供凭据",
            file=sys.stderr,
        )
        return 2

    client = Client(
        args.base_url,
        api_key=args.api_key,
        token=args.token,
        timeout=args.timeout,
        verify=not args.insecure,
    )

    doc_filter = set(args.knowledge_id) if args.knowledge_id else None
    rows = []
    seen_texts = set()
    document_count = 0
    chunk_count = 0
    stale_output_count = 0
    stale_skipped_count = 0

    try:
        for kb_item in iter_knowledges(client, args.kb_id):
            knowledge_id = kb_item.get("id") or kb_item.get("ID")
            if not knowledge_id:
                continue
            if doc_filter and knowledge_id not in doc_filter:
                continue
            document_count += 1
            try:
                for chunk in iter_chunks(client, knowledge_id):
                    chunk_count += 1
                    for row in extract_rows(args.kb_id, kb_item, chunk):
                        if args.current_only and row["stale"]:
                            stale_skipped_count += 1
                            continue
                        if args.dedupe:
                            key = row["question"].strip().casefold()
                            if key in seen_texts:
                                continue
                            seen_texts.add(key)
                        if row["stale"]:
                            stale_output_count += 1
                        rows.append(row)
            except APIError as e:
                print(f"警告: 跳过文档 {knowledge_id}: {e}", file=sys.stderr)
    except APIError as e:
        print(f"错误: {e}", file=sys.stderr)
        return 1

    out = sys.stdout
    close_out = False
    if args.output:
        out = open(args.output, "w", encoding="utf-8", newline="")
        close_out = True
    try:
        if args.format == "table":
            write_table(rows, out)
        elif args.format == "tsv":
            write_tsv(rows, out)
        elif args.format == "csv":
            write_csv(rows, out)
        else:
            json.dump(rows, out, ensure_ascii=False, indent=2)
            out.write("\n")
    finally:
        if close_out:
            out.close()

    if not args.quiet:
        notes = []
        if stale_output_count:
            notes.append(f"过期 {stale_output_count} 条")
        if stale_skipped_count:
            notes.append(f"已过滤过期 {stale_skipped_count} 条")
        stale_note = f"（{'，'.join(notes)}）" if notes else ""
        print(
            f"扫描文档 {document_count} 个，分块 {chunk_count} 个，"
            f"输出辅助召回问题 {len(rows)} 条{stale_note}",
            file=sys.stderr,
        )
    return 0


if __name__ == "__main__":
    sys.exit(main())
