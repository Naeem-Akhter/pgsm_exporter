#!/bin/sh
# Fails when a pull request breaks the metric stability policy
# (docs/stability.md): a stable or beta metric in the base branch's
# metrics.lock must still be there with the same labels, either at the
# same level or marked deprecated. Deprecated metrics may be removed.
#
#   hack/check-metrics-lock.sh <base metrics.lock> <new metrics.lock>
set -eu
base=$1
new=$2
awk '
  /^#/ || NF == 0 { next }
  FNR == NR { lvl[$1] = $2; lab[$1] = $3; next }
  ($1 in lvl) { nlvl[$1] = $2; nlab[$1] = $3 }
  END {
    bad = 0
    for (m in lvl) {
      if (lvl[m] != "stable" && lvl[m] != "beta") continue
      if (!(m in nlvl)) {
        printf "%s (%s) was removed without being deprecated first\n", m, lvl[m]; bad = 1
      } else if (nlab[m] != lab[m]) {
        printf "%s (%s) labels changed from \"%s\" to \"%s\"\n", m, lvl[m], lab[m], nlab[m]; bad = 1
      } else if (nlvl[m] != lvl[m] && nlvl[m] != "deprecated" && !(lvl[m] == "beta" && nlvl[m] == "stable")) {
        printf "%s level changed from %s to %s; only promotion to stable or deprecation is allowed\n", m, lvl[m], nlvl[m]; bad = 1
      }
    }
    if (bad) print "See docs/stability.md for the deprecation process."
    exit bad
  }
' "$base" "$new"
