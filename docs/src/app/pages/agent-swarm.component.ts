import { Component } from '@angular/core';
import { RouterLink } from '@angular/router';
import { CodeComponent } from '../code/code.component';
import { FileComponent } from '../file/file.component';

@Component({
  selector: 'app-agent-swarm',
  imports: [CodeComponent, RouterLink, FileComponent],
  template: `
    <h2>Docker, Compose and Swarm</h2>

    <p>
      The agent is deliberately boring: a small image holding one static Go binary, the binaries
      it serves and no shell at all, an SSH server with nothing behind it to reach. By default it
      needs no data volume and no configuration: the state it keeps, its host key, lives in the
      container. Its job is to <em>be inside</em> the overlay networks and act there on the CLI's
      behalf: it dials services (<code>direct-tcpip</code>), and for a session that serves a name
      it creates the name, stops the service deployed under it and mounts its volumes. The
      same image runs on <a routerLink="/kubernetes">Kubernetes</a> too.
    </p>

    <h3>In your stack (recommended)</h3>
    <p>
      The simplest deployment is no deployment at all: add the service to the stack you want to
      plug into. It joins that stack's network automatically - nothing else to declare:
    </p>
    <app-file src="assets/plug-service.yml" download="plug-service.yml" [initial]="'opened'" [preview]="16" />
    <p>
      To let in only the developers a member accepts, uncomment <code>PLUG_ADMISSION: invite</code>.
      On Swarm the agent keeps its members in a Swarm config by itself; on plain Compose, mount the
      <code>plug-members</code> volume the comment shows, or the agent refuses to start. How it
      works under <a routerLink="/security" fragment="admission">admission by approval</a>.
    </p>

    <h3>Standalone - one agent for several stacks</h3>
    <p>
      To cover multiple stacks with a single agent, deploy
      <a href="https://github.com/softwarity/plug/blob/main/deploy/plug-stack.yml" target="_blank"
      rel="noopener">deploy/plug-stack.yml</a> and list their overlay networks explicitly:
    </p>
    <app-code lang="bash">curl -fsSLO https://raw.githubusercontent.com/softwarity/plug/main/deploy/plug-stack.yml
# edit the networks: section, then:
docker stack deploy -c plug-stack.yml plug</app-code>
    <app-file src="assets/plug-stack.yml" download="plug-stack.yml" [preview]="12" [initial]="'opened'" />

    <div class="callout">
      <strong>The networks are the contract.</strong> plug can only reach services on networks the
      agent is attached to - that is also your scoping tool: put the agent in the dev stacks only,
      and production stays out of reach by construction. See
      <a routerLink="/security">Security model</a>.
    </div>

    <h3>Port</h3>
    <p>
      <code>2222</code> is a convention, not a requirement. Publish any port you like and put it in
      the <a routerLink="/profiles">profile</a>. In Swarm's routing mesh the agent is reachable via
      <em>any</em> node's IP.
    </p>

    <h3>Image &amp; tags</h3>
    <div class="table-scroll" role="region" aria-label="Image tags" tabindex="0">
    <table>
      <thead>
        <tr><th scope="col">Tag</th><th scope="col">Meaning</th></tr>
      </thead>
      <tbody>
        <tr><td><code>latest</code></td><td>The newest image of <code>main</code>: the last release, or a later build of <code>main</code> that passed every test</td></tr>
        <tr><td><code>x.y.z</code> / <code>x.y</code> / <code>x</code></td><td>Released versions, named when a tested build of <code>main</code> is approved for release (the release job of the CI workflow), with the GitHub Release of the same version</td></tr>
      </tbody>
    </table>
    </div>
    <p>
      Multi-arch manifest - <code>linux/amd64</code> and <code>linux/arm64</code>, each compiled by
      Go for its architecture, not emulated. Hosted on
      <a href="https://hub.docker.com/r/softwarity/plug" target="_blank" rel="noopener">Docker Hub</a>.
    </p>

    <h3>It also serves the CLI</h3>
    <p>
      The image is multi-stage: it compiles the CLI binaries into <code>/opt/plug/bin/</code> and
      writes <code>/opt/plug/VERSION</code>. The <code>get</code> user serves a fixed, tiny set and
      nothing else - the agent <code>version</code>, a named binary (<code>&lt;os&gt;-&lt;arch&gt;</code>),
      the <code>wintun</code> driver DLL for Windows, and two installers: <code>install</code> for
      Linux/macOS (binaries <strong>embedded</strong>, picked with <code>uname</code>) and
      <code>install-windows</code> (a Git Bash script). The one-liners that call them, per OS,
      are on <a routerLink="/getting-started">Getting started</a>, where they are kept.
    </p>
    <p>
      The version baked into the image (and stamped into every binary) is what the
      <a routerLink="/profiles">launcher</a> asks for to run the matching version. Released images
      carry a real <code>x.y.z</code>; a build of <code>main</code> carries <code>dev</code> and its commit.
    </p>

    <h3>The name in the cluster</h3>
    <p>
      <code>plug -s &lt;name&gt;:&lt;cluster-port&gt;:&lt;local-port&gt; &lt;cmd&gt;</code> publishes the process
      in the cluster under a DNS name, for the lifetime of the session. A dev runs
      <code>plug -s service1:8081:4200 npm start</code> and any workload calling
      <code>http://service1:8081</code> lands on their machine's <code>:4200</code>
      - <strong>no name pre-declared, no redeploy</strong>. When the session ends the name is gone.
    </p>
    <p>
      For that the agent needs to create the DNS name on the fly, which means the Docker socket -
      already in the snippet above, and <strong>required</strong>. With it, plug creates the name
      when the session starts and removes it when the session ends - nothing to pre-declare.
      Without it, use a name you declared yourself (a network alias on the plug service). Either
      way, if the name can't be reached plug stops with the reason - never a silent no-op - and one
      name is served by one session at a time.
    </p>
    <p>
      The name already belongs to a <strong>deployed</strong> service - the very one you are
      developing? plug <strong>takes its place</strong>. The application is really stopped, so it
      consumes no queue and runs no job, and one container, the <strong>stand-in</strong>, is there
      instead for the session. It relays the name to your process, serves you the workload's
      secrets, configs and volumes, and <strong>its log is your process's output</strong>: whatever
      collects the logs of that service receives yours (<code>--no-logs</code> keeps them on your
      machine). On Swarm the stand-in runs in the service itself, which keeps its name, labels,
      networks, published ports and logging driver; on Compose it is a container beside the stopped one, with
      its labels, volumes and logging options. The workload is <strong>put back when the session
      ends</strong>, exactly as it was, even across an agent restart. A name held by <em>another live plug session</em> is still refused -
      only a deployed workload is replaced. (Callers holding a cached DNS answer - the JVM
      caches ~30&thinsp;s - may see a few connection errors right at the switch.)
    </p>
    <p>
      Two switch-time facts worth knowing. <strong>Web apps:</strong> your local build and the
      deployed one are <em>different builds</em> served under the same URL - their hashed chunks
      don't overlap, so a browser tab opened on one will fail to lazy-load chunks after a switch.
      <strong>Hard-reload the tab</strong> (Cmd-Shift-R) after switching; keep DevTools'
      “Disable cache” on while developing. <strong>Watch mode:</strong> each rebuild briefly closes
      your local port, so in-cluster callers see a few connection-refused during recompiles -
      normal, it recovers by itself.
    </p>
    <p>
      On <strong>Swarm</strong>, run the agent on a manager node - also already set above. One
      replica is the usual shape and what the snippet deploys, but it is not a requirement: a
      signpost relays to the agent <em>task</em> holding the session, never to the service VIP. Your existing network needs no change (a non-attachable overlay is fine).
    </p>
    <div class="callout">
      <strong>The socket is root on the host.</strong> It is required: plug is here to plug services
      into the cluster, and creating a name takes that access - an agent without it refuses to start
      rather than fail on your first <code>-s</code>. Mount it only on a cluster you trust (the same
      trust plug's no-auth transport already assumes).
    </div>
    <div class="callout">
      <strong>Cluster on the same machine as plug (Docker Desktop)?</strong> Docker forwards
      lookups it cannot answer to the VM's upstream resolver - which inherits your machine's DNS,
      pointed at plug while sessions run. Since 2.2 plug handles this honestly: before minting a
      stand-in IP for a bare name it asks the agent whether the name exists in the cluster (echoes
      of plug's own <code>198.18.x.x</code> range are recognized and discarded), and an absent name
      answers <strong>unknown host</strong> - no more phantom <em>connection refused</em>. Belt and
      braces, or on older agents: Docker Desktop → Settings → Docker Engine, add
      <code>"dns": ["1.1.1.1", "8.8.8.8"]</code> so unknown names never leave the VM at all.
    </div>
    <div class="callout">
      <strong>App seems back only after "a long time"?</strong> On Swarm the address behind a
      served name <em>changes</em> when its signpost is recreated (a session relaunch, or
      <code>plug update</code> rolling the agent). A caller that pools
      <strong>keep-alive connections</strong> and caches DNS - a Java gateway, typically - keeps
      hitting the old address until its pool recycles, which can take a while. plug is already
      answering at the new one: bounce the caller
      (<code>docker service update --force your-gateway</code>) and it reconnects instantly.
    </div>
    <p>
      Installed a launcher before <code>-s</code> existed? Put <code>-s</code> after
      <code>-p</code>/<code>--host</code> - older launchers pass flags they don't know to the core.
    </p>

    <h3>Under the hood</h3>
    <ul>
      <li>Two SSH users: <code>plug</code> (public-key, runs the tunnel) and <code>get</code> (passwordless, <code>ForceCommand</code>-locked to serving a binary) - see <a routerLink="/security">Security model</a>.</li>
      <li>The host key is made on first start and kept in the agent's state directory (<code>/var/lib/plug/state</code>), in the container: a recreated container makes a new one, and an agent that admits by approval keeps its key with its members instead. The install one-liner skips the check (<code>StrictHostKeyChecking=no</code>); plug pins the key from then on, see <a routerLink="/security">Security model</a>.</li>
      <li>The <code>plug</code> account may forward: the CLI splices each flow onto an SSH <code>direct-tcpip</code> channel, so the agent does the real dials from inside the cluster.</li>
      <li>The agent logs to the container's output - <code>docker service logs &lt;stack&gt;_plug</code> is your first debugging stop.</li>
    </ul>
  `,
})
export class AgentSwarmComponent {}
