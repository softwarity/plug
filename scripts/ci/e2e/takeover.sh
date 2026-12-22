#!/usr/bin/env bash
# shellcheck shell=bash disable=SC2154 # the globals come from lib.sh and the setup state
# takeover. Sourced by scripts/ci/e2e-matrix.sh after lib.sh.
#
# takeover: -s on a name a REAL deployed service owns PARKS it BY DEFAULT
# (container stopped, traffic lands on our local process) and RESTORES it when
# the session ends - no flag. Target = this leg's own tko-<leg> service
# (parking a shared one would break the other legs) on this leg's own PORT
# (the -s remote-forward binds that port on the agent globally, and the legs
# run concurrently - a shared port made the second leg's forward be denied by
# the agent). The prober is the in-cluster witness: what does
# http://tko-<leg>:<port>/ answer - before, during, after.
do_takeover() {
  local tname="$tko_name" tport="$tko_port"
  echo "=== takeover: park the deployed $tname, serve ours, restore ==="
  if ! helper_bin echo-local; then
    echo "--- takeover FAIL - echo-local did not build"; sum "**takeover (park+restore)** ❌ (build)"; return 1
  fi
  probe() { prober_fetch "http://$tname:$tport/"; }

  # Baseline: the deployed service answers through the cluster.
  if ! retry_until 3 3 "deployed-$tname" probe; then
    echo "--- takeover FAIL - baseline: prober said '${ru_out:-nothing}' (want deployed-$tname)"
    sum "**takeover (park+restore)** ❌ - baseline"; return 1
  fi

  # Take it over - the DEFAULT, no flag: our local echo must now answer the
  # SAME in-cluster URL. The echo's -ttl ends the session NATURALLY (child
  # exits → plug tears down and restores) - a `kill` on Windows/Git Bash is a
  # TerminateProcess that would skip the teardown, and the restore is exactly
  # what this cell asserts.
  local tko_stop; tko_stop="$(stop_file takeover)"
  "$PLUG" --host "$ip" --port "$port" -s "$tname:$tport:18096" \
    "$root/echo-local$ext" -addr 127.0.0.1:18096 -text "local-$tname" -ttl 100s -stop-file "$tko_stop" >/tmp/takeover.out 2>&1 &
  local tko_pid=$! during="" t0=$(date +%s)
  # 75s, not 36: the ten reads below are ten `plug curl` sessions of a second
  # or two each, after the wait for the first local answer. At 36s the session
  # ended UNDER the reads, the restore put the deployed workload back, and the
  # tail of the ten read "deployed" - which looks exactly like a split route
  # and is not one. Every answer is stamped with its second for that reason.
  sleep 8 # arm + park + end-to-end verify
  # The deployed workload is given the time to stop before ours starts.
  retry_until 10 3 "local-$tname" probe; during="$ru_out"
  # A session that ended on its own before its reads is the failure to read
  # first: its teardown is what puts the deployed workload back.
  local tko_gone=""
  kill -0 "$tko_pid" 2>/dev/null || tko_gone=$(( $(date +%s) - t0 ))
  # Once the name answers at all, every read must be ours (see assert_all for
  # the split route this caught). Up to ten, but only while the session is
  # certainly alive: a read costs 8s on a Windows runner, so ten of them
  # outlive the 100s echo. Reads stop at 85s, and at least five must have fitted.
  local seq_during=""
  if [ "$during" = "local-$tname" ]; then
    aa_clock=$t0
    assert_all probe "local-$tname" 10 "deployed- local-" $((t0 + 85)) 5 || during="$aa_why"
    seq_during="$aa_seq"
  fi
  # Not ours: ask the same prober, at once, which cluster it stands in. Cluster
  # B holds a tko-mac of its own, deployed and answering the same text, so a
  # read that crossed to the other cluster looks exactly like a park that did
  # not happen.
  if [ "$during" != "local-$tname" ]; then
    echo "    the prober these reads went through stands in cluster '$(prober_fetch "http://ident:5678/")' (cluster A is $peer)"
    # And what agent A says it did with the name, from inside the cluster.
    agent_state "$ip" agent | grep -iE "$tname|park|restor|sweep|unserve|lease" | tail -25
    # And the deployed container itself: stopped by the park, or started again
    # (and when) by something other than this session's restore.
    agent_state "$ip" "$tname" | head -3
  fi
  # The reads are in: end the session the natural way (the ttl is the bound
  # for a runner where they take a minute, not a wait for every leg).
  : > "$tko_stop"
  wait_bg "$tko_pid" "the takeover session (ends on its -stop-file, or its -ttl)" 150

  # Session over: the deployed service must be back (its container restarts),
  # and it alone: ten reads, all deployed, or the restore left our route in.
  local after=""
  retry_until 5 3 "deployed-$tname" probe; after="$ru_out"
  # After the first deployed answer the controllers are still swapping slices
  # (the selector's own slice built, plug's mirrored one withdrawn): let it
  # settle, then ten reads. assert_all retries a blink once; what fails is a
  # "local-" answer (our route left in) or an error that stays.
  if [ "$after" = "deployed-$tname" ]; then
    sleep 3
    assert_all probe "deployed-$tname" 10 "deployed- local-" || after="$aa_why"
  fi

  if [ "$during" = "local-$tname" ] && [ "$after" = "deployed-$tname" ]; then
    echo "takeover OK - parked (every read while it lived came to us:$seq_during), then restored (10/10 deployed answers again)"
    sum "**takeover (park+restore)** ✅"; return 0
  fi
  echo "--- takeover FAIL - during='$during' (want local-$tname, every time) after='$after' (want deployed-$tname, every time)"
  echo "    --- takeover session output (it exited $wb_rc${tko_gone:+, and was already gone ${tko_gone}s in}) ---"
  tail -12 /tmp/takeover.out 2>/dev/null | sed 's/^/    /'
  sum "**takeover (park+restore)** ❌ - during \`${during:-nothing}\` · after \`${after:-nothing}\`"; return 1
}
