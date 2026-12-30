#!/usr/bin/env bash
# shellcheck shell=bash disable=SC2154 # the globals come from lib.sh and the setup state
# uninstall. Sourced by scripts/ci/e2e-matrix.sh after lib.sh.
#
# uninstall: plug leaves the machine the cluster's own installer put it on,
# and installs again. The install under test is the real one (setcap on Linux,
# the setuid helper and its root-owned core store on macOS, the SYSTEM service
# and its administrators-only directory on Windows), used a moment before, so
# what holds the datapath is RUNNING when the uninstall starts: the macOS
# daemon, the Windows service that keeps plug.exe and wintun.dll open.
#
# What is asserted is the machine afterwards, not the command's word for it:
# the binary, the cached cores, on macOS the daemon and the system resolver,
# on Windows the service, the directory, the PATH entry and the directory the
# service shared. The profile stays (--keep-config). Then the same one-liner
# installs it again and a session reaches the cluster by name, which is what a
# leftover of the first install would break (a service marked for deletion, a
# core store that is no longer root's, a daemon of the removed core).
#
# Before compat and updatejump, which run on the launcher this cell leaves, and
# after every cell beside the chain: nothing else uses plug while it is gone.
do_uninstall() {
  echo "=== uninstall: plug leaves this machine, then installs again ==="
  local bin="$PLUG" bdir store out rc=0 ok=0 last
  bdir="$(dirname "$PLUG")"
  case "$os" in mac) store=/var/db/plug/versions ;; *) store="$HOME/.plug/versions" ;; esac
  reach() {
    plug_bounded 45 --host "$ip" --port "$port" -c curl -s --max-time 10 -o /dev/null -w '%{http_code}' http://httpbin:8080/get 2>/dev/null | tr -d '\r' | tail -1
  }
  fail() { echo "--- uninstall FAIL - $1"; ok=1; }

  # The machine as its user leaves it: just used. A session a moment ago means,
  # on macOS and Windows, a datapath still held.
  if ! retry_until 3 3 200 reach; then
    echo "--- uninstall FAIL - baseline: a session before the uninstall got '${ru_out:-nothing}' from httpbin (want 200)"
    sum "**uninstall, then install again** ❌ - baseline"; return 1
  fi
  # A cached core in the store, as a launcher leaves one once it has run a
  # version other than its own. The build under test runs its own, so the
  # store is empty on a leg: one is planted where plug keeps them, with the
  # owner plug gives them. On macOS that is root, and removing a root-owned
  # store without sudo is what the setuid helper is there for.
  local planted="$store/0.0.0-e2e"
  if [ "$os" = mac ]; then
    sudo mkdir -p "$planted" && sudo sh -c "printf x > '$planted/plug'" && sudo chown -R root:wheel /var/db/plug
  else
    mkdir -p "$planted" && printf x > "$planted/plug"
  fi
  if [ ! -e "$planted/plug" ]; then
    echo "--- uninstall FAIL - baseline: could not put a cached core under $store, so the cell would prove nothing about the store"
    sum "**uninstall, then install again** ❌ - baseline"; return 1
  fi
  case "$os" in
    mac) ps_all | grep '[_]_plug-daemon' >/dev/null || echo "    (no daemon running at this point: its stop is not exercised on this run)" ;;
    win) sc.exe query plug 2>/dev/null | grep RUNNING >/dev/null || echo "    (the service is not running at this point: its stop is not exercised on this run)" ;;
  esac

  out="$(plug_bounded 120 uninstall --keep-config </dev/null 2>&1 | tr -d '\r')" || rc=$?
  printf '%s\n' "$out" | sed 's/^/    /'
  [ "$rc" = 0 ] || fail "plug uninstall left with exit $rc"
  last="$(printf '%s\n' "$out" | tail -1)"
  [ "$last" = "[plug] plug uninstalled." ] || fail "its last line is '$last', not '[plug] plug uninstalled.': it named something it could not remove"

  [ ! -e "$bin" ] || fail "the binary is still at $bin"
  [ ! -e "$store" ] || fail "the core store is still at $store"
  [ ! -e "$HOME/.plug/versions" ] || fail "the cache under ~/.plug is still there"
  grep -qx "host = $ip" "$HOME/.plug/e2e-a.conf" 2>/dev/null || fail "the profile e2e-a did not survive --keep-config"
  case "$os" in
    mac)
      [ ! -e /var/db/plug ] || fail "/var/db/plug is still there: $(ls -A /var/db/plug 2>/dev/null | tr '\n' ' ')"
      if ps_all | grep '[_]_plug-daemon' >/dev/null; then
        fail "a plug daemon is still running: $(ps_all | grep '[_]_plug-daemon' | head -2 | cut -c1-160)"
      fi
      if scutil --dns 2>/dev/null | grep '198\.18\.' >/dev/null; then
        fail "the system resolver still points at plug"
      fi
      ;;
    win)
      if sc.exe query plug >/dev/null 2>&1; then
        fail "the datapath service is still installed: $(sc.exe query plug 2>&1 | tr -d '\r' | grep -E 'STATE|FAILED' | head -1)"
      fi
      [ ! -e "$bdir" ] || fail "the install directory is still there: $(ls -A "$bdir" 2>/dev/null | tr '\n' ' ')"
      [ ! -e "$(cygpath "${PROGRAMDATA:-C:\\ProgramData}")/plug" ] || fail "%ProgramData%\\plug is still there"
      if reg query 'HKCU\Environment' //v Path 2>/dev/null | tr -d '\r' | grep -i 'Programs\\plug' >/dev/null; then
        fail "the user PATH still names the install directory"
      fi
      # The binary that ran the uninstall was moved aside and is deleted once
      # it has ended; a few seconds, bounded here.
      local aside="" n=0
      while [ "$n" -lt 20 ]; do
        aside="$(ls /tmp/plug-uninstalled-*.exe "$(cygpath "$LOCALAPPDATA")"/Temp/plug-uninstalled-*.exe 2>/dev/null | head -1)"
        [ -z "$aside" ] && break
        sleep 2; n=$((n + 1))
      done
      [ -z "$aside" ] || fail "the binary moved aside is still there after 40s: $aside"
      ;;
  esac
  if [ "$ok" -ne 0 ]; then
    # Put back whatever the verdict, so the diagnosis below can run a session.
    install_plug >/dev/null 2>&1 || true
    sum "**uninstall, then install again** ❌"; return 1
  fi
  echo "    plug is gone: binary, cores$( [ "$os" = mac ] && echo ', daemon, resolver' )$( [ "$os" = win ] && echo ', service, directory, PATH, shared directory' ); the profile stayed"

  echo "    --- install again, the same one-liner ---"
  if ! install_plug; then
    echo "--- uninstall FAIL - plug does not install again on the machine it just left"
    sum "**uninstall, then install again** ❌ - reinstall"; return 1
  fi
  { echo "PLUG='$PLUG'"; grep -v '^PLUG=' "$envfile"; } > "$envfile.new" && mv "$envfile.new" "$envfile"
  if ! "$PLUG" test --host "$ip" --port "$port"; then
    echo "--- uninstall FAIL - the plug installed again cannot reach cluster A"
    sum "**uninstall, then install again** ❌ - reinstall"; return 1
  fi
  if ! retry_until 5 4 200 reach; then
    echo "--- uninstall FAIL - installed again, a session got '${ru_out:-nothing}' from httpbin (want 200)"
    [ "$os" = win ] && sc.exe query plug 2>&1 | tr -d '\r' | sed 's/^/    /'
    sum "**uninstall, then install again** ❌ - no session after the reinstall"; return 1
  fi
  echo "uninstall OK - nothing of plug was left but the profile, and it installed again and reached the cluster by name"
  sum "**uninstall, then install again** ✅"
}
