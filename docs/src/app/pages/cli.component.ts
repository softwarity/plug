import { Component } from '@angular/core';
import { RouterLink } from '@angular/router';
import { CodeComponent } from '../code/code.component';

@Component({
  selector: 'app-cli',
  imports: [CodeComponent, RouterLink],
  template: `
    <h2>CLI reference</h2>

    <p>
      Every plug command on one page, each linking to the section that details it.
    </p>

    <h3>Running a command</h3>
    <p>
      One invocation shape, two stances - a process either <strong>serves a name</strong> in the
      cluster or is a <strong>pure client</strong> of it (one or the other, never neither):
    </p>
    <app-code lang="bash">plug [-p profile] -s my-app:8080:3000 npm run start:dev   # a service: the cluster calls it by name
plug [-p profile] -c psql -h postgres                     # a pure client: DB tools, one-off scripts</app-code>
    <p>
      Details in <a routerLink="/getting-started">Getting started</a>; mechanics in
      <a routerLink="/how-it-works">How it works</a>.
    </p>
    <p>
      plug exits with your command's status. One exception: when the cluster ends the session on
      purpose (a gateway's administrator closing it, your key withdrawn, your membership revoked),
      plug stops your command as Ctrl-C would, says who ended it and why, does not reconnect, and
      exits with <code>77</code>.
    </p>

    <h3>Commands</h3>
    <div class="table-scroll" role="region" aria-label="Commands" tabindex="0">
    <table>
      <thead>
      <tr>
        <th scope="col">command</th>
        <th scope="col">what it does</th>
        <th scope="col">details</th>
      </tr>
      </thead>
      <tbody>
      <tr>
        <td><code>plug ls</code></td>
        <td>list profiles (name, host:port)</td>
        <td><a routerLink="/profiles">Profiles</a></td>
      </tr>
      <tr>
        <td><code>plug test [profile]</code></td>
        <td>check an agent is reachable, print its version</td>
        <td><a routerLink="/profiles">Profiles</a></td>
      </tr>
      <tr>
        <td><code>plug doctor [-p profile] [--fix]</code></td>
        <td>
          health-check everything plug touches, remedy next to each finding; lists the live
          sessions of this machine that serve a name, under their profile, and checks each name
          answers end to end, from the cluster to your process; <code>--fix</code> applies the
          safe repairs; offers a pre-filled (redacted) GitHub issue
        </td>
        <td><a routerLink="/getting-started">Getting started</a></td>
      </tr>
      <tr>
        <td><code>plug mounts</code></td>
        <td>
          from another terminal: the volumes the live sessions on this machine have mounted,
          with the local path of each. Most are the automatic ones a takeover places under a
          session directory, so this is where to find a workload's data to open it in an
          editor or a file browser
        </td>
        <td></td>
      </tr>
      <tr>
        <td><code>plug update [-p profile] [&lt;tag&gt;] [--force]</code></td>
        <td>
          the agent refreshes itself from its registry, then this launcher from the agent.
          A tag <strong>switches the channel</strong> the deployment follows -
          <code>tag</code> for the newest release, <code>latest</code> for the latest stream, or a
          branch tag such as <code>feat-09</code>. A release <em>older</em> than the one the
          cluster runs is refused unless <code>--force</code> says the rollback is meant.
          The agent checks the tag exists before
          repointing anything.
        </td>
        <td><a routerLink="/getting-started">Getting started</a></td>
      </tr>
      <tr>
        <td><code>plug config [-p profile] [update=none|notify|auto]</code></td>
        <td>
          show that cluster's update policy, or set it: <code>none</code> never looks,
          <code>notify</code> (the default) tells you and offers to apply, <code>auto</code>
          applies it. Kept in the profile; a cluster served by a gateway decides for itself
        </td>
        <td><a routerLink="/profiles">Profiles</a></td>
      </tr>
      <tr>
        <td><code>plug keygen [-p profile] [--renew]</code></td>
        <td>
          give the profile a key pair of its own, kept in <code>~/.plug/keys/</code>, and print the
          public half to enrol with whoever operates the cluster. An existing key is kept:
          <code>--renew</code> replaces it
        </td>
        <td><a routerLink="/security">Security model</a></td>
      </tr>
      <tr>
        <td><code>plug pubkey [-p profile]</code></td>
        <td>print the profile's public key and nothing else, ready to paste where it is enrolled</td>
        <td><a routerLink="/security">Security model</a></td>
      </tr>
      <tr>
        <td><code>plug -p &lt;profile&gt; requests</code></td>
        <td>
          on a cluster that admits by approval: the keys waiting to be let in, numbered; the ones
          you pick are accepted. A member's command, like the two below
        </td>
        <td><a routerLink="/security" fragment="admission">Admission by approval</a></td>
      </tr>
      <tr>
        <td><code>plug -p &lt;profile&gt; accept &lt;key&gt;</code></td>
        <td>accept one key, by the 12 characters the newcomer's plug printed</td>
        <td><a routerLink="/security" fragment="admission">Admission by approval</a></td>
      </tr>
      <tr>
        <td><code>plug -p &lt;profile&gt; members</code></td>
        <td>the members, numbered; the ones you pick are revoked, after a confirmation each</td>
        <td><a routerLink="/security" fragment="admission">Admission by approval</a></td>
      </tr>
      <tr>
        <td><code>plug -p &lt;profile&gt; revoke &lt;key&gt;</code></td>
        <td>revoke one member, by the key <code>members</code> shows: the form a script runs</td>
        <td><a routerLink="/security" fragment="admission">Admission by approval</a></td>
      </tr>
      <tr>
        <td><code>plug rn &lt;old&gt; &lt;new&gt;</code></td>
        <td>rename a profile (alias: <code>mv</code>)</td>
        <td><a routerLink="/profiles">Profiles</a></td>
      </tr>
      <tr>
        <td><code>plug rm &lt;profile&gt;</code></td>
        <td>remove a profile</td>
        <td><a routerLink="/profiles">Profiles</a></td>
      </tr>
      <tr>
        <td><code>plug version [-p profile]</code></td>
        <td>
          bare: this launcher's version; with a profile (or <code>-H</code>): that cluster
          <em>agent's</em> version - one bare value, script-friendly
        </td>
        <td><a routerLink="/profiles">Versions</a></td>
      </tr>
      <tr>
        <td><code>plug versions</code></td>
        <td>the whole picture: launcher, cached cores, and each profile's agent version</td>
        <td><a routerLink="/profiles">Versions</a></td>
      </tr>
      <tr>
        <td><code>plug prune</code></td>
        <td>
          delete at once the cached cores no cluster runs any more: each profile's agent is asked
          which version it runs, and those stay. Without it the cache still trims itself: a core no
          session launched for 30 days leaves when a new one is downloaded
        </td>
        <td><a routerLink="/profiles">Versions</a></td>
      </tr>
      <tr>
        <td><code>plug about</code></td>
        <td>what plug is, in a few lines</td>
        <td><a routerLink="/">About</a></td>
      </tr>
      <tr>
        <td><code>plug uninstall [--purge|--keep-config]</code></td>
        <td>
          remove plug from this machine: what holds the datapath (the macOS daemon, the Windows
          service), its binaries and the cached cores. Your profiles stay unless you say yes when
          asked; <code>--purge</code> removes them without asking, <code>--keep-config</code> keeps
          them without asking. Whatever it could not remove is named, and the last line says so.
          On Windows, where the service was installed from an elevated shell, it is removed from
          one: from any other shell the command says so and changes nothing
        </td>
        <td></td>
      </tr>
      <tr>
        <td><code>plug mcp</code></td>
        <td>
          an <strong>MCP server</strong> over stdio, for an AI coding agent (Claude Code, Cursor,
          Copilot). What an agent lacks is not the ability to run <code>plug -s …</code>, it is
          knowing what to run and reading what came of it. The server answers with structure: the
          profiles this machine knows, <code>doctor</code> check by check with the remedy, a
          workload's environment (<code>env_of</code>, secret-looking values masked unless asked),
          whether a name exists in the cluster, the agent's own report. One entry in the editor's
          MCP config - <code>{{ '{' }}"command": "plug", "args": ["mcp"]{{ '}' }}</code> - covers
          every profile, whatever version each cluster runs: the server is the launcher, and the
          launcher already follows each cluster's agent. Per-agent setup on the
          <a routerLink="/mcp">MCP page</a>.
        </td>
      </tr>
      </tbody>
    </table>
    </div>

    <h3>Options</h3>
    <p>
      A short option takes its value as the next word (<code>-s web:80:3000</code>), a long one
      after an equals sign (<code>--serve=web:80:3000</code>). <code>--no-env</code> and
      <code>--no-mount</code>, whose value is optional, take it after the equals sign only: alone,
      they leave the next word to be your command.
    </p>
    <div class="table-scroll" role="region" aria-label="Options" tabindex="0">
    <table>
      <thead>
      <tr>
        <th scope="col">option</th>
        <th scope="col">what it does</th>
        <th scope="col">details</th>
      </tr>
      </thead>
      <tbody>
      <tr>
        <td><code>-p, --profile=&lt;name&gt;</code></td>
        <td>use profile <code>~/.plug/&lt;name&gt;.conf</code> (created on first use)</td>
        <td><a routerLink="/profiles">Profiles</a></td>
      </tr>
      <tr>
        <td><code>-H, --host=&lt;host&gt;</code> <code>--port=&lt;port&gt;</code></td>
        <td>point at a cluster directly, no profile (default port <code>2222</code>)</td>
        <td><a routerLink="/profiles">Profiles</a></td>
      </tr>
      <tr>
        <td><code>-s, --serve=&lt;name:cluster-port:local-port&gt;</code></td>
        <td>
          serve this process under a cluster name for the session (repeatable; a deployed owner of
          the name is stopped for the session, then put back). <code>local-port</code> may be a
          <strong>name</strong> instead of a number - plug then picks a free port per session and
          writes it into your command wherever <code>&#123;NAME&#125;</code> appears
        </td>
        <td><a routerLink="/getting-started">Getting started</a></td>
      </tr>
      <tr>
        <td><code>-c, --client</code></td>
        <td>pure consumer - nothing named, no port reserved on the agent</td>
        <td><a routerLink="/getting-started">Getting started</a></td>
      </tr>
      <tr>
        <td><code>--no-env[=A,B]</code></td>
        <td>
          do <strong>not</strong> hand your command the environment of the workload it replaces.
          By default a <code>-s</code> that takes over a deployed service gives your command that
          service's variables, secrets included, and <strong>the cluster's value wins</strong> over
          whatever the shell or a <code>.env</code> left inherited - so the process behaves as in the
          cluster. <code>--no-env</code> alone turns projection off; <code>--no-env=A,B</code> holds
          A and B back to <strong>your</strong> local value (the escape for a test database),
          projecting the rest. On Kubernetes this reads the workload's pod with <code>exec</code>; see the
          <code>pods/exec</code> rule in <code>plug-k8s.yaml</code>, and <code>plug doctor</code>
          says when a cluster lacks it.
        </td>
      </tr>
      <tr>
        <td><code>--env-of=&lt;name&gt;</code></td>
        <td>
          hand your command the environment of <strong>that</strong> deployed workload instead,
          without stopping it: a <code>-c</code> one-off script run with a service's own
          credentials (<code>plug -c --env-of=orders-svc python job.py</code>), or a
          <code>-s</code> that borrows the variables of the service it talks to rather than of
          the one it replaces. Same rules as the default: secrets included, the workload's
          value winning over one your shell or a <code>.env</code> left inherited,
          <code>--no-env=A,B</code> still holding keys back to yours. A bare <code>--no-env</code>
          beside it is refused, it would say two things at once.
        </td>
      </tr>
      <tr>
        <td><code>--mount=&lt;spec&gt;</code></td>
        <td>
          put one of the workload's <strong>volumes</strong> at a path here, <strong>live, read-write</strong>,
          for the session - a Docker volume, a bind, a PersistentVolumeClaim. <strong>By default</strong> every
          data volume of the workload a <code>-s</code> takes over (or <code>--env-of</code> names) is mounted
          without this flag: under the session's temp directory, at its cluster path, the variables naming
          it repointed - the process finds its data where its environment says. <code>--no-mount</code>
          brings nothing the workload mounts, its secret and config files included: your command
          uses yours, at the paths you give it. <code>--no-mount=/a,/b</code> leaves out what is at
          or under those paths, files and volumes alike, and they keep the pod's path. <code>--mount</code> is the
          explicit form, at the exact path: <code>--mount=/data</code> is its <code>/data</code> at <code>/data</code>;
          <code>--mount=data:/srv/data</code> its volume "data" at <code>/srv/data</code>;
          <code>--mount=api:/data:/srv/data</code> names the workload. The mount point (or,
          when it does not exist yet, its nearest existing parent) must be yours: plug mounts
          with privilege and only where you could have written unprivileged. Unnamed, it is the
          <code>-s</code> one or the <code>--env-of</code> one. Repeatable. Nothing is installed:
          the volumes are served from the cluster, by the container that stands in for the workload
          or by a helper beside one that keeps running, and plug mounts them through the tunnel with
          the SMB client your OS ships with - <code>mount_smbfs</code> on macOS as you, the cifs
          module on Linux through mount(2). On Kubernetes that helper is the
          <a routerLink="/kubernetes" fragment="plug-pod">plug pod</a>, a clone of the workload
          serving all its volumes and its secret and config files (read-only, kept current by the
          kubelet) as one share; on Docker and Swarm it is the agent's image with one volume.
          The helper runs without privilege, as the workload, so files are written as the
          workload writes them. A session that dies has its helper reaped by
          the agent within the minute and its mount cleaned by the next run or
          <code>plug doctor --fix</code>. Kubernetes: the helper pod is pinned to the workload's
          node (ReadWriteOnce is one node, not one pod); the RBAC needs <code>pods</code>
          create/delete, re-apply <code>plug-k8s.yaml</code>. The helper listens on
          1445 (on Kubernetes its Service answers on 445) and on OpenShift and OKD satisfies the
          <code>restricted</code> SCC with nothing to grant. On Windows a mount lands on a drive
          letter (an automatic one takes a free letter from Z down; <code>--mount=/data:Y:</code>
          names one), the variables repointed at it the same way. With <code>--dockerrun</code>
          the container gets the volume at its exact cluster path.
        </td>
      </tr>
      <tr>
        <td><code>--no-logs</code></td>
        <td>
          keep your command's output on this machine. By default, while you serve a deployed name,
          what your command writes on stdout and stderr goes to your terminal <strong>and</strong> to
          the log of the container that stands in for the workload, where the cluster's log
          collector reads it, line for line. It never slows your command down: if the connection
          cannot follow, lines are lost there, not here, and the session says so once. A bare
          interactive shell (<code>plug -s orders:80:3000 bash</code>) keeps its terminal to itself.
          Needs plug ≥ 3.0 on both sides.
        </td>
      </tr>
      <tr>
        <td><code>--no-repoint</code></td>
        <td>
          leave your command's <strong>arguments</strong>, and the paths your files write, as
          written. By default an argument that names
          a path the workload mounts names the file plug brings over (a secret or config file) or
          the live mount (a volume), as the variables do:
          <code>plug -s ui:443:PORT ng serve --port=&#123;PORT&#125; --ssl-cert=/etc/tls/tls.crt</code>
          serves with the pod's certificate. The whole argument, or the value after the first
          <code>=</code> of a <code>-option</code>; never a piece of a longer argument, never inside
          <code>sh -c '…'</code> (use the variables there). A pod path written in a
          <strong>file</strong> is served too, and no file of yours is written: a
          <code>$&#123;NAME:default&#125;</code> or a <code>.env</code> line gets its variable set, a
          key of a Spring Boot, Quarkus, Micronaut or .NET configuration gets the variable that
          overrides it, and a configuration file your command names is handed over as a copy with
          the paths repointed (<a routerLink="/how-it-works" fragment="pod-paths-in-files">details</a>).
          The session says each one, file and line, which arguments keep the pod's path because the
          file was not brought over, and which mounted paths nothing names at all, with where they
          are on your machine. The files are served live from the cluster, so on Kubernetes a
          Secret renewed during the session (cert-manager) is seen within about a minute; a Swarm
          secret never changes under a service, a new one comes with a new deployment.
          <code>--dockerrun</code> needs none of it, the container has the files at their cluster path.
        </td>
      </tr>
      <tr>
        <td><code>--dockerrun</code></td>
        <td>
          run the <strong>container</strong> as the cluster member instead of the process:
          <code>plug -c --dockerrun docker run --rm my-image</code>. Your image is not modified and
          nothing is rebuilt; <code>-s</code> and <code>-c</code> mean what they always mean. plug
          holds the data path in a sidecar container and runs yours in its network namespace.
          Your line means what it means on any container: <code>-p 3000:3000</code> publishes the
          port on this machine, <code>--network my-net</code> joins a docker network whose
          containers answer by name (after the cluster's), <code>-h</code> and
          <code>--add-host</code> name the container and its hosts. plug gives those to the
          sidecar, which owns the network, and passes the rest as written; it reads the line with
          the options your docker CLI lists, so a new docker option needs nothing from plug. A
          <code>-v</code>, <code>--mount</code> or <code>--tmpfs</code> on the line takes its path
          from the workload's: the container gets yours. <code>docker run</code> only, in the
          foreground: a <code>-d</code> on the line is left out, since a detached container would
          outlive the network it was given. Refused before anything starts: <code>-P</code> (name
          the ports with <code>-p</code>), <code>--dns</code> (names resolve through plug) and
          <code>--network host</code> or <code>none</code>. The sidecar lives exactly as long as
          plug: a Ctrl-C, a closed terminal or a plug killed outright all end the session, and what
          it took over on the cluster is given back at once. This machine needs no privilege: docker
          grants them inside the sidecar
        </td>
        <td><a routerLink="/getting-started">Getting started</a></td>
      </tr>
      <tr>
        <td><code>-h, --help</code></td>
        <td>show the built-in help (this page, condensed)</td>
        <td></td>
      </tr>
      </tbody>
    </table>
    </div>

    <h3>Rarely needed</h3>
    <ul>
      <li><code>plug down</code> - tear down plug's background state now (it does so by itself ~30&nbsp;s after the last session; this is the impatient path). It is never needed to pick up a new version - closing your sessions is - and a resolver left stale by a datapath that died is repaired by <code>plug doctor --fix</code>.</li>
      <li><code>plug install-service</code> / <code>plug remove-service</code> - Windows only: create/remove the datapath service (one elevated run; the <a routerLink="/getting-started">installer</a> already does it).</li>
      <li><code>plug init</code> - run the profile wizard explicitly (it runs by itself when no profile exists).</li>
      <li><code>PLUG_DOCKER_IMAGE</code> - the image <code>--dockerrun</code> takes its Linux plug binary from. Defaults to the published <code>softwarity/plug</code> matching your CLI; set it when running a plug built from source, whose version was never published.</li>
      <li><code>PLUG_STRICT_HOSTKEY</code> - what plug does when an agent's host key changed. Unset, it refuses for an agent that said it keeps its key (one that admits by approval) and pins the new key with a notice for any other. <code>1</code> refuses for every agent, <code>0</code> pins the new key for every agent. See <a routerLink="/security">Security model</a>.</li>
      <li><code>PLUG_KEEPALIVE_SECS</code> - how often plug checks that the tunnel still answers, in seconds (15 by default). Two checks missed in a row and it reconnects. Lower it on a link that drops an idle connection sooner than that.</li>
      <li><code>PLUG_DNS_TRACE=1</code> - log every DNS answer plug gives, one line each: the name, the type, the result. For a name the system says it cannot resolve, it tells whether plug was asked at all and what it answered. Read it where the datapath logs: the session's own output on Linux, <code>/var/run/plug/daemon.log</code> on macOS, <code>%ProgramData%\\plug\\service.log</code> on Windows. The datapath reads the variable when it starts, so run <code>plug down</code> first on macOS, and on Windows set it for the machine and restart the service.</li>
    </ul>
  `,
})
export class CliComponent {}
