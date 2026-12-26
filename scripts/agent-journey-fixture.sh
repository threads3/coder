#!/bin/sh
# Create a disposable, offline example for docs/self-hosted-agents.md.
# Only generated files enter the bundle. Do not inherit the caller's repository.
set -eu
umask 077
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
root="$(mktemp -d "${TMPDIR:-/tmp}/coder-example.XXXXXXXX")"
cd "$root"
git init -q -b main exporter

cat >'日报.csv' <<'EXAMPLE'
日期,咨询量,解决量
周一,120,96
周二,150,111
周三,130,117
EXAMPLE

cat >'exporter/exporter.py' <<'EXAMPLE'
import csv
from pathlib import Path


def export(data, target):
    if isinstance(target, Path):
        with target.open('w', encoding='utf-8', newline='') as stream:
            export(data, stream)
        return
    writer = csv.writer(target)
    for value in data[:-1]:
        writer.writerow([value])
EXAMPLE

cat >'exporter/check.py' <<'EXAMPLE'
import csv
import io
from exporter import export

out = io.StringIO()
export(['1', '2', '3', '4', '5'], out)
rows = list(csv.reader(io.StringIO(out.getvalue())))
print("input 5, output", len(rows))
assert len(rows) == 5
EXAMPLE

cat >'exporter/app.py' <<'EXAMPLE'
import io
from http.server import BaseHTTPRequestHandler, HTTPServer
from exporter import export

class Demo(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        if self.path == '/export.csv':
            self.send_header('Content-Type', 'text/csv')
            self.send_header('Content-Disposition', 'attachment; filename="export.csv"')
            target = io.StringIO()
            export(['1', '2', '3', '4', '5'], target)
            data = target.getvalue().encode()
        else:
            self.send_header('Content-Type', 'text/html; charset=utf-8')
            data = '<h1>导出测试</h1><a href="/export.csv">导出 5 行</a>'.encode()
        self.end_headers()
        self.wfile.write(data)

HTTPServer(('127.0.0.1', 18829), Demo).serve_forever()
EXAMPLE

# Stable fixture identity and timestamp keep the base commit reproducible.
export GIT_AUTHOR_NAME=Demo GIT_AUTHOR_EMAIL=demo@example.invalid
export GIT_COMMITTER_NAME="$GIT_AUTHOR_NAME" GIT_COMMITTER_EMAIL="$GIT_AUTHOR_EMAIL"
export GIT_AUTHOR_DATE="1798297959 +0800" GIT_COMMITTER_DATE="1798297959 +0800"
git -C exporter add exporter.py app.py check.py
git -C exporter commit -qm 'Demo CSV export'
git -C exporter bundle create ../exporter.bundle main HEAD
printf 'Fixture directory: %s\n' "$(pwd -P)"
printf 'Expected base commit: %s\n' "$(git -C exporter rev-parse HEAD)"
