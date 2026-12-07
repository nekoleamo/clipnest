#!/usr/bin/env bash
# rss-watch：盯住 clipnest 进程的内存，用来验收「连续预览 10 张 4K 图，RSS 增量 < 150MB」。
#
#   sh tools/rss-watch.sh           # 每 0.5 秒打一行，Ctrl-C 结束，最后给峰值与增量
#   sh tools/rss-watch.sh 0.2       # 改采样间隔
#
# 用法：先启动 app 并记下第一行（基线），然后在面板里连续翻 10 张 4K 图，再 Ctrl-C。
set -u
interval="${1:-0.5}"

pid=$(pgrep -f "clipnest.app/Contents/MacOS/clipnest" | head -1)
if [ -z "${pid}" ]; then
  pid=$(pgrep -x clipnest | head -1)
fi
if [ -z "${pid}" ]; then
  echo "没找到 clipnest 进程：先启动 app（open -a clipnest）再跑这个脚本" >&2
  exit 1
fi

first=""
last=0
peak=0
trap 'echo; echo "基线 ${first} MB · 峰值 ${peak} MB · 增量 $((peak - first)) MB（验收线 150 MB）"; exit 0' INT TERM
while :; do
  kb=$(ps -o rss= -p "${pid}" 2>/dev/null | tr -d ' ')
  [ -z "${kb}" ] && { echo "进程没了"; exit 0; }
  mb=$((kb / 1024))
  [ -z "${first}" ] && first="${mb}"
  [ "${mb}" -gt "${peak}" ] && peak="${mb}"
  last="${mb}"
  printf 'RSS %s MB\r' "${mb}"
  sleep "${interval}"
done
