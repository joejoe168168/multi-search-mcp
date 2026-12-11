#!/usr/bin/env python3
"""SearchHub command-line helper for AI agents. Standard library only.

  searchhub.py search "query" [-n 8] [--fanout] [--time-range week] ...
  searchhub.py extract URL [URL ...] [--max-chars 20000] [--start 0]
  searchhub.py status

Needs SEARCHHUB_API_KEY. SEARCHHUB_URL overrides the server address.
"""
import argparse
import json
import os
import sys
import urllib.error
import urllib.request

BASE = os.environ.get("SEARCHHUB_URL", "{{BASE_URL}}").rstrip("/")


def call(method, path, body=None):
    key = os.environ.get("SEARCHHUB_API_KEY", "").strip()
    if not key:
        sys.exit("SEARCHHUB_API_KEY is not set. Ask the user for their SearchHub key "
                 f"(see {BASE}/portal) and export it.")
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(BASE + path, data=data, method=method, headers={
        "Authorization": "Bearer " + key,
        "Content-Type": "application/json",
        "User-Agent": "searchhub-skill/1",
    })
    try:
        with urllib.request.urlopen(req, timeout=180) as r:
            return r.read().decode("utf-8", "replace"), 0
    except urllib.error.HTTPError as e:
        text = e.read().decode("utf-8", "replace")
        try:
            text = json.loads(text).get("error", text)
        except ValueError:
            pass
        retry = e.headers.get("Retry-After")
        msg = f"HTTP {e.code}: {text.strip()}"
        if retry:
            msg += f" (retry after {retry} seconds)"
        return msg, 1
    except urllib.error.URLError as e:
        return f"cannot reach {BASE}: {e.reason}", 1


def main():
    ap = argparse.ArgumentParser(description="Search the web through SearchHub.")
    sub = ap.add_subparsers(dest="cmd", required=True)

    s = sub.add_parser("search", help="search the web")
    s.add_argument("query", nargs="+")
    s.add_argument("-n", "--max-results", type=int)
    s.add_argument("--fanout", action="store_true", help="query several providers and merge")
    s.add_argument("--depth", choices=["fast", "basic", "advanced"])
    s.add_argument("--topic", choices=["general", "news", "finance"])
    s.add_argument("--time-range", choices=["day", "week", "month", "year"])
    s.add_argument("--start-date")
    s.add_argument("--end-date")
    s.add_argument("--include-domains", nargs="+")
    s.add_argument("--exclude-domains", nargs="+")
    s.add_argument("--answer", action="store_true", help="include a short generated answer")
    s.add_argument("--objective")
    s.add_argument("--providers", nargs="+")
    s.add_argument("--json", action="store_true")

    e = sub.add_parser("extract", help="read web pages as markdown")
    e.add_argument("urls", nargs="+")
    e.add_argument("--max-chars", type=int)
    e.add_argument("--start", type=int, help="character offset to continue a long page")
    e.add_argument("--query", help="what you are looking for on the page")
    e.add_argument("--depth", choices=["basic", "advanced"])
    e.add_argument("--providers", nargs="+")
    e.add_argument("--json", action="store_true")

    sub.add_parser("status", help="show which providers are usable")
    a = ap.parse_args()

    if a.cmd == "search":
        body = {"query": " ".join(a.query), "max_results": a.max_results,
                "strategy": "fanout" if a.fanout else None, "depth": a.depth, "topic": a.topic,
                "time_range": a.time_range, "start_date": a.start_date, "end_date": a.end_date,
                "include_domains": a.include_domains, "exclude_domains": a.exclude_domains,
                "include_answer": a.answer or None, "objective": a.objective, "providers": a.providers,
                "format": "json" if a.json else None}
        out, rc = call("POST", "/v1/search", {k: v for k, v in body.items() if v is not None})
    elif a.cmd == "extract":
        body = {"urls": a.urls, "max_chars": a.max_chars, "start_index": a.start, "query": a.query,
                "depth": a.depth, "providers": a.providers, "format": "json" if a.json else None}
        out, rc = call("POST", "/v1/extract", {k: v for k, v in body.items() if v is not None})
    else:
        out, rc = call("GET", "/v1/status")
    print(out, file=sys.stderr if rc else sys.stdout)
    sys.exit(rc)


if __name__ == "__main__":
    main()
