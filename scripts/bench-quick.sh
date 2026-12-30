#!/usr/bin/env bash
# Short write benchmark that compares your working tree (uncommitted changes included)
# against a base commit, to catch a large slowdown before a long benchmark run.
#
# Usage: ./scripts/bench-quick.sh [base-ref]        base-ref defaults to HEAD
#
# Settings (environment variables):
#   BENCH_WRITES     writes per run (default 4000000, about 480 MB: enough flushes for
#                    L0->L1 compactions to run; about 4-5 minutes in total with the defaults)
#   BENCH_COUNT      runs per side; base and current alternate, so drift on the machine
#                    affects both equally (default 5)
#   BENCH_PATTERN    benchmarks to run (default 'BenchmarkPut$': sequential and random keys)
#   BENCH_THRESHOLD  percent slowdown in the median that fails the script (default 10)
#
# It exits with 1 when a median got slower than the threshold. Short runs vary by a few
# percent, so treat a result near the threshold as a reason to rerun, and confirm real
# changes with the long benchmarks in benchmarks/README.md.
#
# What it catches: slower writes (ns/op), crashes or wrong results in flush and
# compaction, and compaction that becomes slow enough to fall behind (settle-s). In a
# run this short compaction usually keeps up, so a smaller compaction slowdown won't show.
set -euo pipefail

cd "$(dirname "$0")/.."
repo=$(pwd)

base_ref=${1:-HEAD}
writes=${BENCH_WRITES:-4000000}
count=${BENCH_COUNT:-5}
pattern=${BENCH_PATTERN:-'BenchmarkPut$'}
threshold=${BENCH_THRESHOLD:-10}

base_sha=$(git rev-parse --verify --quiet "$base_ref^{commit}") || {
	echo "Unknown commit: $base_ref" >&2
	exit 2
}

TMPDIR=${TMPDIR:-/tmp}
work=$(mktemp -d "${TMPDIR%/}/shunyadb-bench-quick.XXXXXX")
cleanup() { git -C "$repo" worktree remove --force "$work/base" >/dev/null 2>&1 || true; }
trap cleanup EXIT

step() { printf '\n==> %s\n' "$1"; }

step "Build base ($base_ref, ${base_sha:0:7}) and current working tree"
git worktree add --detach --quiet "$work/base" "$base_sha"
(cd "$work/base" && go test -c -o "$work/base.test" ./internal/storage/)
go test -c -o "$work/current.test" ./internal/storage/

run() { # $1 = side (base or current), $2 = package dir to run in
	(cd "$2/internal/storage" && "$work/$1.test" -test.run '^$' -test.bench "$pattern" \
		-test.benchtime "${writes}x" -test.count 1 -test.timeout 60m) | tee -a "$work/$1.txt" |
		grep '^Benchmark' || true
}

for i in $(seq 1 "$count"); do
	step "Run $i of $count: base"
	run base "$work/base"
	step "Run $i of $count: current"
	run current "$repo"
done

step "Medians (lower is better for ns/op and settle-s)"
# A benchmark line is: name N value unit value unit ...
awk -v threshold="$threshold" '
	FNR == 1 { side = (FILENAME ~ /base\.txt$/) ? "base" : "current" }
	/^Benchmark/ {
		name = $1; sub(/-[0-9]+$/, "", name)
		if (!(name in seen)) { seen[name] = 1; names[++n] = name }
		for (f = 3; f < NF; f += 2) {
			unit = $(f + 1)
			if (unit != "ns/op" && unit != "settle-s") continue
			key = side SUBSEP name SUBSEP unit
			vals[key, ++cnt[key]] = $f
		}
	}
	function median(key,    i, j, t, m, a) {
		m = cnt[key]
		for (i = 1; i <= m; i++) a[i] = vals[key, i]
		for (i = 2; i <= m; i++) { t = a[i]; for (j = i - 1; j >= 1 && a[j] > t; j--) a[j + 1] = a[j]; a[j + 1] = t }
		return (m % 2) ? a[(m + 1) / 2] : (a[m / 2] + a[m / 2 + 1]) / 2
	}
	END {
		printf "%-32s %-9s %12s %12s %9s\n", "benchmark", "metric", "base", "current", "change"
		failed = 0
		for (i = 1; i <= n; i++) {
			split("ns/op settle-s", units, " ")
			for (u = 1; u <= 2; u++) {
				bk = "base" SUBSEP names[i] SUBSEP units[u]
				ck = "current" SUBSEP names[i] SUBSEP units[u]
				if (!cnt[bk] || !cnt[ck]) continue
				b = median(bk); c = median(ck)
				note = ""
				if (b >= 0.001) {
					change = sprintf("%+.1f%%", (c - b) / b * 100)
					# settle-s under half a second is mostly timing noise, so it never fails the run
					if ((c - b) / b * 100 > threshold && (units[u] == "ns/op" || c - b > 0.5)) { note = "  SLOWER"; failed = 1 }
				} else change = "n/a"
				printf "%-32s %-9s %12.3f %12.3f %9s%s\n", names[i], units[u], b, c, change, note
			}
		}
		if (failed) { printf "\nSlower than the %s%% threshold. Rerun to rule out noise.\n", threshold; exit 1 }
		printf "\nNo slowdown over the %s%% threshold.\n", threshold
	}
' "$work/base.txt" "$work/current.txt" || status=$?

if command -v benchstat >/dev/null 2>&1; then
	step "benchstat"
	benchstat "$work/base.txt" "$work/current.txt"
fi

printf '\nRaw output: %s/base.txt and %s/current.txt\n' "$work" "$work"
exit "${status:-0}"
