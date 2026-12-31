#!/usr/bin/env bash
# shellcheck shell=bash disable=SC2154 # the globals come from lib.sh and the setup state
# mount. Sourced by scripts/ci/e2e-matrix.sh after lib.sh.
#
# The live mount: a workload's volumes on the runner, read AND written, with
# nothing installed. One workload per leg (vol-<os>: busybox serving its
# volume over http, VOL_DIR=/data in its environment), so three legs mount
# three volumes at once. Two scenarios on EVERY OS:
#   AUTOMATIC  -c --env-of vol-<os>, no flag: the volume is mounted on its
#              own and $VOL_DIR is repointed at it (a session directory on
#              macOS/Linux, a drive letter on Windows) - the process finds its
#              data where its environment says.
#   EXPLICIT   --mount vol-<os>:/data:<where>, at a place of our choosing (a
#              directory; on Windows the drive letter Y:).
# Each reads the workload's seed through the mount and writes a file through
# it; the assertion that proves the bytes are in the volume is the one made
# through the CLUSTER: the workload serves what was written, fetched by name
# through plug - which holds whatever the runner's shell may read. After the
# sessions nothing of plug's may stay mounted.
#
# Kubernetes adds a third, on the legs that mount on a directory: DISTROLESS,
# --mount vol-dl:/data, a workload (http-echo) whose image runs as USER 65532
# and whose spec names no user. The helper is the workload's clone, so the
# file a leg writes through the mount must be owned by 65532, read back
# through the cluster (the busybox beside it lists the volume with ls -ln).
#
# And on every OS, CRASH: a session holding a mount is killed with -9. The
# next session mounts at the same place, and where the dead session's share
# was still mounted it says it unmounted it.
do_mount() {
  echo "=== live mount ==="
  local vname="$vol_name" vport="$vol_port" mp
  if [ "$os" = win ]; then
    mp="Y:"
  else
    mp="${RUNNER_TEMP:-/tmp}/plug-vol-$leg"; rm -rf "$mp"; mkdir -p "$mp"
  fi
  still_mounted() { # anything of plug's left mounted, printed
    # Not W: on Windows: the resilience cell runs beside this one and holds a
    # share there across its agent's restart, which is its to judge.
    if [ "$os" = win ]; then net use 2>/dev/null | grep -i "plug-mnt" | grep -vi " W: "; else mount | grep "plug-vol-"; fi
  }
  vol_served() { plug curl -s --max-time 10 "http://$vname:$vport/$1" 2>/dev/null | tr -d '\r'; }
  served() { # $1 = file, $2 = want: the workload serves the file written through the mount
    retry_until 6 2 "$2" vol_served "$1" && return 0
    echo "--- mount FAIL - the workload does not serve $1 written through the mount (got '${ru_out:-nothing}', want '$2')"
    return 1
  }
  local out ok=0 tag
  : > /tmp/mount.err
  # AUTOMATIC: no flag; $VOL_DIR arrives repointed at the live mount.
  tag="auto-by-$leg-$$"
  out="$(perl -e 'alarm 150; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" -c --env-of "$vname" \
    bash -c 'echo "VOL_DIR=$VOL_DIR"; cat "$VOL_DIR/seed.txt" && echo && printf "%s" "'"$tag"'" > "$VOL_DIR/from-auto.txt" && echo WROTE' 2>>/tmp/mount.err | tr -d '\r')"
  local vd; vd="$(echo "$out" | grep "^VOL_DIR=" | head -1 | cut -d= -f2-)"
  if [ -z "$vd" ] || [ "$vd" = "/data" ]; then echo "--- mount FAIL - VOL_DIR was not repointed at a live mount (got '${vd:-nothing}')"; ok=1; fi
  echo "$out" | grep -q "seed-from-$vname" || { echo "--- mount FAIL - automatic: the seed was not read through \$VOL_DIR ($vd)"; ok=1; }
  echo "$out" | grep -q "WROTE" || { echo "--- mount FAIL - automatic: writing through \$VOL_DIR ($vd) failed"; ok=1; }
  served from-auto.txt "$tag" || ok=1
  # EXPLICIT: at a place of our choosing.
  tag="explicit-by-$leg-$$"
  out="$(perl -e 'alarm 150; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" -c --mount "$vname:/data:$mp" \
    bash -c "cat '$mp/seed.txt' && echo && printf '%s' '$tag' > '$mp/from-plug.txt' && echo WROTE" 2>>/tmp/mount.err | tr -d '\r')"
  echo "$out" | grep -q "seed-from-$vname" || { echo "--- mount FAIL - explicit: the seed was not read through the mount at $mp (got: ${out:-nothing})"; ok=1; }
  echo "$out" | grep -q "WROTE" || { echo "--- mount FAIL - explicit: writing through the mount at $mp failed"; ok=1; }
  served from-plug.txt "$tag" || ok=1
  local dl=""
  if [ "$family" = k8s ] && [ "$os" != win ]; then
    local dmp="${RUNNER_TEMP:-/tmp}/plug-vol-dl-$leg" dfile="from-$leg.txt"
    rm -rf "$dmp"; mkdir -p "$dmp"
    out="$(perl -e 'alarm 150; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" -c --mount "vol-dl:/data:$dmp" \
      bash -c "printf '%s' '$leg' > '$dmp/$dfile' && echo WROTE" 2>>/tmp/mount.err | tr -d '\r')"
    echo "$out" | grep -q "WROTE" || { echo "--- mount FAIL - distroless: writing through the mount at $dmp failed (got: ${out:-nothing})"; ok=1; }
    dl_owner() { plug curl -s --max-time 10 "http://vol-dl:8123/owners.txt" 2>/dev/null | tr -d '\r' | awk -v f="$dfile" '$NF == f { print $3 }'; }
    if retry_until 6 2 65532 dl_owner; then
      dl=", distroless ($dfile owned by 65532, the image's user)"
    else
      echo "--- mount FAIL - distroless: $dfile written through the mount is owned by '${ru_out:-nothing}', want 65532 (vol-dl's image USER)"; ok=1
    fi
  fi
  # CRASH: a session holding a mount dies with no teardown (kill -9 on its
  # tree). Where the OS keeps the share mounted with nobody behind it, the next
  # session that mounts must find it, say so, unmount it and mount its own, at
  # the same place: the user simply runs the command again. On macOS a dead
  # share is not a detail: a stat on it waits ten minutes in the kernel, which
  # is why nothing here touches the path between the kill and the next session.
  local cmp cpid crashed="" was=""
  if [ "$os" = win ]; then
    cmp="X:"
  else
    cmp="${RUNNER_TEMP:-/tmp}/plug-vol-crash-$leg"; rm -rf "$cmp"; mkdir -p "$cmp"
  fi
  mounted_crash() { # the crashed session's share, as the OS lists it (no stat)
    if [ "$os" = win ]; then net use 2>/dev/null | tr -d '\r' | grep -i " $cmp "; else mount | grep -F " $cmp "; fi
  }
  : > /tmp/mount-crash.out
  "$PLUG" --host "$ip" --port "$port" -c --mount "$vname:/data:$cmp" \
    bash -c "cat '$cmp/seed.txt' && echo && echo HELD && sleep 120" >/tmp/mount-crash.out 2>&1 &
  cpid=$!
  local cn=0
  while [ "$cn" -lt 90 ] && ! grep HELD /tmp/mount-crash.out >/dev/null 2>&1 && kill -0 "$cpid" 2>/dev/null; do
    sleep 1; cn=$((cn + 1))
  done
  if ! grep HELD /tmp/mount-crash.out >/dev/null 2>&1; then
    echo "--- mount FAIL - crash: the session to kill never held its mount at $cmp"
    tail -8 /tmp/mount-crash.out | sed 's/^/    /'; ok=1
    hard_kill_tree "$cpid"; wait "$cpid" 2>/dev/null || true
  else
    hard_kill_tree "$cpid"; wait "$cpid" 2>/dev/null || true
    sleep 2
    was="$(mounted_crash || true)"
    tag="crash-by-$leg-$$"
    # The next session. On macOS the system may still be giving up on the dead
    # share when it starts: a forced unmount of smbfs waits for that, plug
    # gives it ten seconds, then says so with what to do, and does not mount
    # over it. The developer runs the command again a moment later. So does
    # this cell, for as long as that is what plug said, and it says how many
    # runs it took. (Two macOS legs in five on 31 December, the day after this
    # part was written, where one run had always been enough.)
    local ctry=1
    : > /tmp/mount-crash.all
    while :; do
      : > /tmp/mount-crash.err
      out="$(perl -e 'alarm 150; exec @ARGV or exit 127' "$PLUG" --host "$ip" --port "$port" -c --mount "$vname:/data:$cmp" \
        bash -c "cat '$cmp/seed.txt' && echo && printf '%s' '$tag' > '$cmp/from-crash.txt' && echo WROTE" 2>/tmp/mount-crash.err | tr -d '\r')"
      cat /tmp/mount-crash.err >> /tmp/mount.err
      cat /tmp/mount-crash.err >> /tmp/mount-crash.all
      echo "$out" | grep "WROTE" >/dev/null && break
      grep "still giving up on it" /tmp/mount-crash.err >/dev/null || break
      [ "$ctry" -lt 4 ] || break
      ctry=$((ctry + 1)); sleep 15
    done
    echo "$out" | grep "seed-from-$vname" >/dev/null || { echo "--- mount FAIL - crash: after a session was killed, the next one did not read the seed at $cmp (got: ${out:-nothing})"; ok=1; }
    echo "$out" | grep "WROTE" >/dev/null || { echo "--- mount FAIL - crash: after a session was killed, the next one could not write at $cmp"; ok=1; }
    served from-crash.txt "$tag" || ok=1
    if [ -n "$was" ]; then
      # It outlived its session: the next one must have said it cleaned it.
      if grep "left by a previous session" /tmp/mount-crash.all >/dev/null; then
        crashed=", and a killed session's share (still mounted: $(printf '%s' "$was" | head -1 | cut -c1-60)) unmounted by the next"
        [ "$ctry" = 1 ] || crashed="$crashed, at run $ctry of the command"
      elif [ "$ctry" -gt 1 ] && echo "$out" | grep "WROTE" >/dev/null; then
        # The system finished giving up between two runs: the unmount the
        # first one had asked for went through after its ten seconds.
        crashed=", and a killed session's share the system took over 10s to let go (plug said so), mounted at the same place at run $ctry of the command"
      else
        echo "--- mount FAIL - crash: $cmp was still mounted after the kill, and the next session did not say it unmounted it"
        echo "    it was: $was"; ok=1
      fi
    else
      crashed=", and after a killed session (whose share the OS dropped with it) the next mounted at the same place"
    fi
  fi
  if left="$(still_mounted)" && [ -n "$left" ]; then
    echo "--- mount FAIL - still mounted after the sessions: $left"; ok=1
  fi
  if [ "$ok" -ne 0 ]; then
    echo "--- plug said:"; cat /tmp/mount.err; sum "**live mount** ❌"; return 1
  fi
  echo "mount OK - automatic (\$VOL_DIR → $vd) and explicit ($mp): seed read, file written, served by the workload, unmounted after$dl$crashed"; sum "**live mount** ✅"
}
