import { Component } from '@angular/core';
import { RouterLink } from '@angular/router';

type St = 'ok' | 'warn' | 'no' | 'na';

interface Row {
  feat: string;
  os?: St[]; // [Linux, macOS, Windows] for OS sections
  st?: St; // single status for flat sections
  note?: string;
  sub?: boolean;
}
interface Section {
  title: string;
  flat?: boolean;
  rows: Row[];
}
// A limit of what has been demonstrated, never of what plug does: every hole
// is the grid's "partial" state, so it carries no severity of its own.
interface Hole {
  t: string;
  d: string;
}

@Component({
  selector: 'app-coverage',
  imports: [RouterLink],
  styles: [
    `
      .lead { max-width: 66ch; }
      .snap { font-family: var(--font-mono); font-size: 0.8rem; color: var(--text-muted); margin: 4px 0 0; }

      .legend { display: flex; flex-wrap: wrap; gap: 16px; margin: 18px 0 6px; font-size: 0.82rem; }
      .legend span { display: inline-flex; align-items: center; gap: 7px; color: var(--text-muted); }
      .dot { width: 15px; height: 15px; border-radius: 50%; display: inline-grid; place-items: center;
             font-size: 10px; font-weight: 700; color: var(--text-on-accent); }
      .d-ok { background: var(--cov-ok); } .d-warn { background: var(--cov-warn); }
      .d-no { background: var(--cov-no); } .d-na { background: var(--cov-na); }

      .holes { display: grid; grid-template-columns: repeat(auto-fit, minmax(250px, 1fr)); gap: 12px; margin: 12px 0 8px; }
      .hole { border-radius: 10px; position: relative; overflow: hidden; }
      .hole::before { content: ''; position: absolute; left: 0; top: 0; bottom: 0; width: 3px; background: var(--cov-warn); }
      .hole .t { font-weight: 600; margin: 3px 0 6px; color: var(--text-primary); font-size: 0.92rem; }
      .hole .d { font-size: 0.83rem; color: var(--text-secondary); line-height: 1.45; }

      section.cov { margin-top: 30px; }
      .s-title { font-size: 0.82rem; letter-spacing: 0.12em; text-transform: uppercase; color: var(--accent-purple);
                 margin: 0 0 10px; display: flex; align-items: center; gap: 12px; font-weight: 600; }
      .s-title::after { content: ''; flex: 1; height: 1px; background: var(--border-color); }

      /* The scroller is the global .table-scroll (styles.scss); the section's
         title already keeps its distance, so its margin goes. */
      .table-scroll { margin: 0; border: 1px solid var(--border-color); border-radius: 10px; }
      table.cov { border-collapse: collapse; width: 100%; min-width: 640px; margin: 0; font-size: 0.88rem; }
      table.cov th, table.cov td { padding: 9px 13px; border-bottom: 1px solid var(--border-color); text-align: left; vertical-align: middle; }
      table.cov tbody tr:last-child td, table.cov tbody tr:last-child th { border-bottom: none; }
      table.cov thead th { background: var(--bg-secondary); font-size: 0.7rem; letter-spacing: 0.06em;
                           text-transform: uppercase; color: var(--text-muted); font-weight: 600; }
      table.cov th.c, table.cov td.c { text-align: center; width: 92px; }
      /* nowrap kept the short labels on one line, but one 71-character entry in
         Data path then set the width of its whole table and squeezed the notes
         into a vertical ribbon. Cap the label column and let only the long ones
         wrap; give the notes a floor so they always have room to read. */
      /* The feature cell is the row's HEADER (th scope="row"), so a screen reader
         names every status cell with it. It must still look like the plain cell
         it always was: the global 'table th' rule bolds it and paints it, undo
         both here. */
      th.feat { font-family: var(--font-mono); font-size: 0.83rem; color: var(--text-primary);
                white-space: normal; max-width: 44ch; font-weight: 400; background: none; }
      th.feat.sub { color: var(--text-secondary); padding-left: 22px; position: relative; }
      th.feat.sub::before { content: '↳'; position: absolute; left: 8px; color: var(--text-muted); }
      td.note { color: var(--text-secondary); font-size: 0.83rem; white-space: normal; min-width: 22ch; }
      table.cov tbody tr:hover td, table.cov tbody tr:hover th { background: var(--accent-purple-faint); }

      .cell { display: inline-grid; place-items: center; width: 26px; height: 26px; border-radius: 7px;
              font-family: var(--font-mono); font-weight: 700; font-size: 0.95rem; }

      /* The glyph in a status cell is a picture of the state, not the state: a
         screen reader used to read this grid as "!", "-", "✕". The real word
         rides along in a .sr-only span (styles.scss), out of sight and out of
         the layout. */
      .st-ok .cell { background: var(--accent-green-bg); color: var(--cov-ok); }
      .st-warn .cell { background: var(--accent-yellow-bg); color: var(--cov-warn); }
      /* The red, lightened a little: on its own wash the plain accent is 4.41:1,
         a hair under the 4.5:1 a glyph of this size needs. */
      .st-no .cell { background: var(--accent-red-bg); color: color-mix(in srgb, var(--cov-no) 90%, white); }
      .st-na .cell { background: var(--text-muted-bg); color: var(--cov-na); }

      :host { --cov-ok: var(--accent-green); --cov-warn: var(--accent-yellow); --cov-no: var(--accent-red); --cov-na: var(--text-muted); }
    `,
  ],
  template: `
    <h2>Coverage matrix</h2>
    <p class="lead">
      What works where - features × OS. One process run
      <strong>as if it were inside the cluster</strong>, via a userspace TUN over an SSH tunnel.
    </p>
    <p class="snap">CI re-proves install → grid → multicluster → reverse path → takeover → crash-recovery on every push, on 3 OSes × 3 cluster families (compose, Swarm, Kubernetes); rows noted <em>bench</em> are runtime-proven locally, not yet in CI</p>

    <div class="legend">
      <span><i class="dot d-ok" aria-hidden="true">✓</i> works (proven at runtime)</span>
      <span><i class="dot d-warn" aria-hidden="true">!</i> partial - not yet e2e-validated</span>
      <span><i class="dot d-no" aria-hidden="true">✕</i> not yet</span>
      <span><i class="dot d-na" aria-hidden="true">-</i> n/a by design</span>
    </div>

    @for (sec of sections; track sec.title) {
      <section class="cov">
        <h3 class="s-title">{{ sec.title }}</h3>
        <div class="table-scroll" role="region" [attr.aria-label]="sec.title" tabindex="0">
          <table class="cov">
            <thead>
              @if (sec.flat) {
                <tr><th scope="col">Item</th><th scope="col" class="c">Support</th><th scope="col">Notes</th></tr>
              } @else {
                <tr>
                  <th scope="col">Feature</th>
                  @for (o of os; track o) { <th scope="col" class="c">{{ o }}</th> }
                  <th scope="col">Notes</th>
                </tr>
              }
            </thead>
            <tbody>
              @for (r of sec.rows; track r.feat) {
                <tr>
                  <th scope="row" class="feat" [class.sub]="r.sub" [innerHTML]="r.feat"></th>
                  @if (sec.flat) {
                    <td class="c st-{{ r.st }}"><span class="cell" aria-hidden="true">{{ glyph(r.st!) }}</span><span class="sr-only">{{ label(r.st!) }}</span></td>
                  } @else {
                    @for (s of r.os!; track $index) {
                      <td class="c st-{{ s }}"><span class="cell" aria-hidden="true">{{ glyph(s) }}</span><span class="sr-only">{{ label(s) }}</span></td>
                    }
                  }
                  <td class="note" [innerHTML]="r.note || ''"></td>
                </tr>
              }
            </tbody>
          </table>
        </div>
      </section>
    }

    <!-- section.cov, like every block above: it carries the 30px that separates a
         title from the table before it. A bare h3 sits flush against it. -->
    <section class="cov">
      <h3 class="s-title">What is not proven yet</h3>
      <p class="lead">
        Two things the grid above cannot claim. Both are marked
        <i class="dot d-warn" role="img" aria-label="partial">!</i> in it,
        and neither is a gap in what plug does - they are limits of what has been <em>demonstrated</em>.
      </p>
      <div class="holes">
        @for (h of holes; track h.t) {
          <div class="card hole">
            <div class="t">{{ h.t }}</div>
            <div class="d">{{ h.d }}</div>
          </div>
        }
      </div>
    </section>

    <div class="callout">
      <strong>How this matrix is proven.</strong> Every CI run installs plug FROM the cluster on
      all three OSes (the real one-liners and privilege grants), runs the 4-language ×
      8-protocol grid natively over a mesh, and asserts simultaneous multicluster, outage
      recovery, env passthrough both ways (your variables reach the command, a parked workload's reach it too and the cluster's value wins over an inherited one - <code>--no-env=KEY</code> holds a key back to yours, and <code>-c --env-of</code> reads a running workload's without taking it over, and a MOUNTED FILE is projected and read at its path - a k8s secret, a Compose secret, a Swarm config), the LIVE MOUNT of the workload's volume (automatic: the variable naming it repointed at the mount; explicit: <code>--mount</code>; a file written through it is served back by the workload - a Compose volume, a Swarm volume, a PersistentVolumeClaim on kind), the reverse direction (a cluster workload - and an
      external caller through a published gateway - reaches a runner-served name) and
      launcher/core version compat. See
      <a routerLink="/how-it-works">How it works</a>
      and the <a routerLink="/roadmap">roadmap</a>.
    </div>
  `,
})
export class CoverageComponent {
  protected readonly os = ['Linux', 'macOS', 'Windows'];

  protected glyph(s: St): string {
    return { ok: '✓', warn: '!', no: '✕', na: '-' }[s];
  }

  // The same four states in words. The glyph is aria-hidden and this rides
  // beside it in a visually hidden span, so each of the ~150 status cells has a
  // name; scope="col"/"row" supply the OS and the feature around it. The
  // wording matches the legend, which is fifty lines above and, being a
  // separate block, tells a screen-reader user nothing about a given cell.
  protected label(s: St): string {
    return { ok: 'works', warn: 'partial', no: 'not yet', na: 'not applicable' }[s];
  }

  protected readonly holes: Hole[] = [
    {
      t: 'Linux and Windows under a real corporate VPN client',
      d: 'What a VPN does to DNS is proven in CI on all three OSes: the selftest fabricates an extra adapter carrying a resolver that knows a name nothing else knows, and asserts plug follows it - and follows it back down when the VPN goes away. It also declares a domain of its own for that VPN, the split DNS every corporate client pushes, and asserts a name under it resolves while that domain is declared. What no fabricated VPN proves is a real client on Linux and Windows: split-tunnel routing, MTU, and clients that intercept DNS on a loopback address.',
    },
    {
      t: 'Load, and laptop sleep/wake',
      d: 'Duration itself is covered now: a weekly soak holds one session for four hours against the PUBLISHED image, with traffic that re-resolves the name and opens a fresh connection every couple of seconds, and it asserts a trend rather than a threshold - memory, open descriptors and thread count must not climb between the first half of the run and the second, and every round must answer. What it does not do is LOAD: one connection at a time and short requests, so high connection counts and big transfers remain unexercised. Nor laptop sleep/wake, which no CI runner can perform.',
    },
  ];

  protected readonly sections: Section[] = [
    {
      title: 'Install & privilege',
      rows: [
        { feat: 'Install from the cluster (one-liner)', os: ['ok', 'ok', 'ok'], note: '<code>install | sh</code> · <code>install-windows | bash -s -- &lt;host&gt;</code> (Git Bash)' },
        { feat: 'No sudo/admin to install', os: ['ok', 'ok', 'ok'], note: 'binaries + PATH; one UAC only to create the service' },
        { feat: 'One-time privilege grant at install', os: ['ok', 'ok', 'ok'], note: 'setcap · setuid helper · SCM SYSTEM service (validated on a real box)' },
        { feat: '<b>plug &lt;cmd&gt;</b> without sudo/admin', os: ['ok', 'ok', 'ok'], note: 'Windows: a non-elevated launcher starts the SYSTEM service via its ACL (proven, LIMITED token)' },
        { feat: 'Child runs as you (privilege drop)', os: ['ok', 'ok', 'na'], note: "caps don't cross exec · Credential drop · service is SYSTEM" },
        { feat: 'A plug that is not the installed one says so', os: ['na', 'ok', 'na'], note: 'on macOS a build or a copy holds none of the privilege a session needs: it names itself and the way out, whether a daemon runs or not. <b>In CI</b>: a copy of the installed plug, run beside a live session' },
        { feat: 'Pre-create profile at install', os: ['ok', 'ok', 'ok'], note: 'reads host/port off the live ssh' },
        { feat: 'amd64 <em>and</em> arm64', os: ['ok', 'ok', 'ok'], note: 'six binaries; Windows arm64 native, no WSL2, and its WinTUN driver is exercised on a windows-11-arm CI runner' },
        { feat: 'Uninstall', os: ['ok', 'ok', 'ok'], note: 'stops what holds the datapath (the macOS daemon, the Windows service, which it removes), then removes the binaries, the cached cores and, when asked, the profiles; on Windows also the driver library, the install directory, its PATH entry and the directory shared with the service. <b>In CI on all three OSes</b>: a cell uninstalls the real install right after a session, checks the machine rather than the command\'s word, then installs again and reaches the cluster' },
      ],
    },
    {
      title: 'Data path',
      rows: [
        { feat: 'Userspace TUN (IP-layer capture)', os: ['ok', 'ok', 'ok'], note: '/dev/net/tun · utun · WinTUN' },
        { feat: 'Cluster-name DNS (real apps)', os: ['ok', 'ok', 'ok'], note: 'private resolv.conf · scutil store · WinTUN search-suffix + NRPT' },
        { feat: 'Single-label name via <code>getaddrinfo</code>', os: ['ok', 'ok', 'ok'], note: 'the real app path; Windows needs the <code>.plug</code> search suffix to issue a DNS query' },
        { feat: 'Works under a corporate VPN', os: ['warn', 'ok', 'warn'], note: 'macOS: GlobalProtect and OpenVPN Connect, on real corporate networks' },
        { feat: "Keeps the VPN's own names resolving (split DNS)", os: ['ok', 'ok', 'ok'], note: 'a VPN adds a resolver scoped to its domain, and plug keeps sending that domain to it - macOS reads SupplementalMatchDomains, Windows the NRPT, and on Linux systemd-resolved applies its routing domains behind the stub plug relays to. <b>In CI on all three OSes</b>: the selftest declares a domain of its own for its fake VPN, asserts a name under it resolves through plug, then stops resolving once the domain is withdrawn' },
        { feat: 'Follows the resolver when a VPN comes up, drops, or the network changes', os: ['ok', 'ok', 'ok'], note: 'the servers are not a startup fact - <b>in CI on all three OSes</b>: the selftest fabricates a VPN (an extra adapter carrying a resolver that knows a name nothing else knows) and asserts that name resolves <i>through plug</i>, then stops when the VPN goes away. Includes what a VPN does not cause: on macOS one network service serves every SSID, so changing Wi-Fi moves the resolvers without moving the service. <code>plug doctor</code> reports where lookups actually go' },
        { feat: 'Every runtime (Node/JVM/Py/Go/gRPC)', os: ['ok', 'ok', 'ok'], note: 'IP-level capture, socket never touched' },
        { feat: 'A CONTAINER as a cluster member (<code>--dockerrun</code>)', os: ['ok', 'warn', 'warn'], note: 'an unmodified image joins the cluster through a sidecar that holds the datapath - no Dockerfile change. CI cell on all three cluster families (Linux runners); on macOS and Windows the CLI side (docker found in PATH, native host paths, host.docker.internal for volumes, the container\'s exit status) is tested in CI against a fake docker, and Docker Desktop itself was verified by hand on a mac' },
        { feat: 'Native selftest (datapath proof)', os: ['ok', 'ok', 'ok'], note: 'green on all three in CI, plus a windows-11-arm leg opening a real arm64 WinTUN device' },
        { feat: 'e2e protocol matrix (8 protos × 4 langs)', os: ['ok', 'ok', 'ok'], note: 'native over a Tailscale mesh, against all THREE cluster families - compose, Swarm and Kubernetes (kind) - the same by-name path on Linux, macOS and Windows' },
        { feat: 'Split-horizon (short→cluster, FQDN→direct)', os: ['ok', 'ok', 'ok'], note: 'decided by the shape of the name - no config' },
        { feat: 'Reverse: serve a local port to the cluster (<code>-s</code>)', os: ['ok', 'ok', 'ok'], note: 'SSH remote-forward - a cluster workload fetches the runner in CI, path self-verified at startup; re-arm after reconnect <b>in CI</b> (the resilience cell restarts the agent mid-session)' },
        { feat: 'Reverse: external caller → published gateway → runner (HTTP)', os: ['ok', 'ok', 'ok'], note: 'a POST to a PUBLISHED cluster gateway calls a <code>-s</code> name that lands on the runner\'s local sink; the correlation id AND the full request path round-trip back (root and a deep path) - the API-gateway use case, proven from outside the cluster' },
        { feat: '<code>-s</code> name provisioned dynamically (no redeploy)', os: ['ok', 'ok', 'ok'], note: 'CI serves a name declared nowhere, from a linux/mac/win client, on all three backends: docker-sock signpost container (Compose), Swarm-service signpost on a <b>non-attachable overlay</b> (Swarm), Service through the namespaced Role of the agent (k8s) - created &amp; torn down per session, swept on agent restart' },
        { feat: 'Takeover of a deployed name (default)', os: ['ok', 'ok', 'ok'], note: 'a deployed workload owning a <code>-s</code> name is stopped for the session, a stand-in in its place, and restored on exit - <b>all three backends in CI</b>, from the three OSes. On each, a job inside the cluster also proves that nothing consumes the workload\'s queue meanwhile, and that its spec is <b>identical</b> afterwards: session ended, or killed with <code>-9</code>. Another session\'s name stays refused; an agent restarted under the session is <b>in CI</b> (resilience cell)' },
        { feat: 'The command\'s output is the workload\'s log', os: ['ok', 'ok', 'ok'], note: 'stdout and stderr, first line and last, read back <b>from the container\'s own log</b> on Compose, Swarm and Kubernetes, <code>--dockerrun</code> and an agent restart included; <code>--no-logs</code> keeps it out. The cluster side is what CI plays (from a Linux client); the client side is the same code on the three OSes' },
        { feat: 'Under Argo CD, self-heal on', os: ['ok', 'ok', 'ok'], note: 'a real Argo CD in CI: with the one rule, <code>managedFieldsManagers: [plug]</code>, the session holds, the application stays <i>Synced</i>, and its next change is still deployed. Without the rule the session says what to set. Flux and Fleet are documented, not played' },
        { feat: 'Self-heal (VPN / sleep / agent restart)', os: ['ok', 'ok', 'ok'], note: 'keepalive times out a zombie connection then reconnects &amp; re-provisions - <b>in CI on all three OSes</b>: the resilience cell restarts the agent mid-session and traffic is back in seconds, the reconnect re-arms; a volume mounted through that agent is read and written again at the same place once the session says it is served again' },
      ],
    },
    {
      title: 'Daemon / persistence',
      rows: [
        { feat: 'Persistent global datapath', os: ['na', 'ok', 'ok'], note: 'Linux autonomous · macOS daemon · Windows SCM service (validated)' },
        { feat: 'Survives process restarts', os: ['ok', 'ok', 'ok'], note: 'per-launch · daemon · service + 30&thinsp;s self-teardown (validated)' },
        { feat: 'Graft (multi-process, same cluster)', os: ['ok', 'ok', 'ok'], note: 'flock leader/graft · service is the single owner (3 concurrent sessions proven)' },
        { feat: '<b>plug down</b>', os: ['na', 'ok', 'ok'], note: 'stops the daemon (macOS) / service (Windows)' },
      ],
    },
    {
      title: 'Multicluster - different clusters at once',
      rows: [
        { feat: 'Simultaneous different clusters', os: ['ok', 'ok', 'ok'], note: 'proven simultaneously in CI on all three - mount-ns · daemon · SYSTEM service' },
        { feat: 'PID-at-connect attribution', os: ['na', 'ok', 'ok'], note: '<code>multiDial</code> shared - proven in CI on macOS and Windows (2 live clusters, same name, right backend)' },
        { feat: 'ppidOf', os: ['ok', 'ok', 'ok'], note: '/proc · ps · ToolHelp (unit-tested)', sub: true },
        { feat: 'pidForLocalPort', os: ['ok', 'ok', 'ok'], note: '/proc/net · netstat · GetExtendedTcpTable (unit-tested)', sub: true },
        { feat: 'procStart (recycle guard)', os: ['ok', 'ok', 'ok'], note: 'ps lstart · /proc stat · GetProcessTimes - rejects a reused PID', sub: true },
        { feat: 'N-tunnel global daemon', os: ['na', 'ok', 'ok'], note: 'one tunnel per cluster in the daemon/service - proven simultaneously in CI (2 live clusters)' },
      ],
    },
    {
      title: 'Profiles & CLI',
      rows: [
        { feat: 'Profiles ~/.plug/*.conf', os: ['ok', 'ok', 'ok'], note: 'create by naming · ls · rm · rn/mv · test' },
        { feat: '-p profile / --host / --port', os: ['ok', 'ok', 'ok'], note: 'flags override the selected profile' },
        { feat: 'Launcher versions (per-cluster)', os: ['ok', 'ok', 'ok'], note: 'versions · <code>.exe</code> + wintun.dll handled on Windows' },
        { feat: 'Host-key TOFU pin', os: ['ok', 'ok', 'ok'], note: 'localhost skipped; pin chowned (macOS)' },
      ],
    },
    {
      title: 'Agent deployment',
      flat: true,
      rows: [
        { feat: 'Docker Compose / Swarm', st: 'ok', note: 'agent image joins the stack network - both in CI (Swarm: a real single-node swarm, the agent as a Swarm service on a non-attachable overlay)' },
        { feat: 'The downloads, as published', st: 'ok', note: 'the snippet (Compose and Swarm) and <code>deploy/plug-stack.yml</code> (Swarm) deployed as a reader deploys them, image and port aside: a session reaches the app by name and the app reaches the name it serves, on every push. The served copies are checked as pinned before the site is published' },
        { feat: 'Kubernetes - NodePort', st: 'ok', note: '<code>deploy/plug-k8s.yaml</code> applied as published (kind) - the CI legs install and run through it on every push' },
        { feat: 'Kubernetes - kubectl port-forward', st: 'ok', note: 'zero exposed port, API-server RBAC - the k8s cluster job answers the agent contract through a live port-forward on every push' },
        { feat: 'Cross-namespace', st: 'ok', note: 'via FQDN <code>svc.othernamespace</code>' },
      ],
    },
    {
      title: 'Design limits (all OS)',
      flat: true,
      rows: [
        { feat: 'UDP / QUIC / ping', st: 'no', note: 'TCP only (SSH tunnel); most clients fall back to TCP' },
        { feat: 'IPv6 literal (hard-coded)', st: 'no', note: 'fake IPs are IPv4; by-name cluster service is fine' },
      ],
    },
  ];
}
