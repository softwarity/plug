import { Component } from '@angular/core';
import { RouterLink } from '@angular/router';
import { CodeComponent } from '../code/code.component';
import { PausableComponent } from '../pausable/pausable.component';

@Component({
  selector: 'app-how-it-works',
  imports: [CodeComponent, PausableComponent, RouterLink],
  styles: [
    `
      /* What every diagram shares is the global .diagram rule (styles.scss). */
      .diagram {
        margin: 20px 0 8px;
        padding: 8px 4px;
      }
      .diagram img {
        min-width: 620px;
        max-width: 900px;
        margin: 0 auto;
      }
      app-pausable + .cap {
        color: var(--text-secondary);
        font-size: 0.92rem;
      }
    `,
  ],
  template: `
    <h2>How it works</h2>

    <p>
      <strong>Your process runs on your machine and behaves as if it ran in the cluster.</strong>
      It calls the cluster's services by their names, the cluster calls it by its name, and it has
      the environment, the files and the data of the service it stands in for. Nothing changes in
      your code or its configuration: you start it with <code>plug</code> in front.
    </p>

    <!--
      The same animated diagram as the About page. An <img>, not an inline SVG:
      the animation is SMIL, which has no CSS off switch, so <picture> is what
      honours prefers-reduced-motion. The still frame is rendered by the deploy
      pipeline and exists on Pages only; where it is missing the source is
      dropped and the <img> shows the animated file. <app-pausable> does that,
      and adds the pause button, which shows the still frame on request.
    -->
    <app-pausable>
    <div class="diagram">
      <picture>
        <source media="(prefers-reduced-motion: reduce)" srcset="media/about-diagram-hero.png" />
        <img src="assets/about-diagram.svg" width="900" height="511" alt="plug in two animated rounds: the browser's GET data is served by the deployed service1, then plug parks it and the same request is served by your machine, which also queries postgres by name." />
      </picture>
    </div>
    </app-pausable>

    <h3>One agent, both directions</h3>
    <p>
      plug talks to a small <strong>agent</strong> that lives in the cluster over encrypted SSH
      connections, all opened from your machine. One carries your process's traffic to the
      cluster; a run that serves a name holds another, its own. Everything travels through them.
    </p>
    <ul>
      <li>
        <strong>Outbound: your process reaches the cluster.</strong> When it asks for
        <code>postgres</code> or <code>rabbitmq</code>, the name is resolved in the cluster and the
        connection is opened from inside it, by the agent. Names that are not the cluster's, a public
        API or <code>localhost</code>, go out as they always did.
      </li>
      <li>
        <strong>Inbound: the cluster reaches your process.</strong> With
        <code>-s api:80:3000</code> your process takes the name <code>api</code> in the cluster, and
        whatever calls <code>api</code> there lands on your local port.
      </li>
    </ul>

    <h3>Taking a deployed service's place</h3>
    <p>
      If the name you serve already belongs to a deployed service, plug <strong>stops</strong> it
      for the session and puts a <strong>stand-in</strong> in its place: one container, with the
      service's name, labels, files and volumes, that runs plug instead of the application. What
      calls the service reaches your process, and the deployed one no longer takes messages off a
      queue you are reading. When your command ends, the service is <strong>restored</strong> as it
      was. Nobody redeploys anything.
    </p>
    <p>
      The stand-in also writes <strong>your process's output</strong>, stdout and stderr, to its own
      log. Whatever reads the logs of that service in the cluster, an OpenTelemetry collector or an
      audit pipeline, reads yours for the length of the session: you can test what your service
      logs, all the way to where it lands. <code>--no-logs</code> keeps it on your machine.
    </p>
    <!-- Same reason for an <img> and a <picture> as the first diagram above. -->
    <app-pausable>
    <div class="diagram">
      <picture>
        <source media="(prefers-reduced-motion: reduce)" srcset="assets/env-diagram-still.png" />
        <img src="assets/env-diagram.svg" width="900" height="511" loading="lazy" alt="A service's configuration in two animated rounds: the deployed api runs with the values, secrets and config files the cluster gives it; then plug parks api, the agent reads that configuration and hands it through the SSH tunnel, and your local api starts with the same values, secrets and files." />
      </picture>
    </div>
    </app-pausable>
    <p class="cap">
      What the cluster gave the service, its values, its secrets, its config files, is read by the
      agent and handed to your process when it starts. You copy nothing by hand, and your process
      behaves as the service did.
    </p>

    <p>Standing in for a service means being it, so your process receives what the service had:</p>
    <ul>
      <li>its <strong>environment</strong>, secrets included, with the cluster's values;</li>
      <li>its <strong>secret and config files</strong>, a certificate or a keystore;</li>
      <li>its <strong>data</strong>: the volumes it mounts, live.</li>
    </ul>
    <p>
      A path of the pod means the same file here, whether a variable names it or your command
      does. The service mounts its certificate at <code>/etc/tls</code>, so your dev server is
      started with the pod's paths and finds the certificate plug brought over:
    </p>
    <pre tabindex="0"><code>plug -s ui:443:PORT ng serve --port=&#123;PORT&#125; --ssl-cert=/etc/tls/tls.crt --ssl-key=/etc/tls/tls.key</code></pre>
    <p>
      Each of the three can be declined or borrowed from another service: see
      <code>--no-env</code>, <code>--env-of</code> and <code>--no-mount</code> in the
      <a routerLink="/cli">CLI reference</a>.
    </p>

    <h3 id="pod-paths">The pod's files: name them in your command</h3>
    <p>
      Your process runs on your machine, not in the pod: nothing is at <code>/etc/tls</code> here.
      plug serves the service's files under a directory of the session, and replaces a pod path
      with that directory <strong>wherever it sees one</strong>:
    </p>
    <ul>
      <li>
        in the service's <strong>variables</strong>: <code>SSL_CERT_FILE=/etc/tls/ca.crt</code>,
        set in its spec, reaches your process already replaced. Nothing to do;
      </li>
      <li>
        in your command's <strong>arguments</strong>: an argument that is the path
        (<code>/etc/tls/tls.crt</code>, also the value of <code>--cert /etc/tls/tls.crt</code>), or
        the value of <code>--cert=/etc/tls/tls.crt</code> and <code>-Dkey=/etc/tls/tls.crt</code>.
      </li>
    </ul>
    <p>
      So a file the cluster provides, a certificate, a key, a configuration file, is written on
      your command line <strong>with the pod's path</strong>, as the service's spec would write it:
    </p>
    <pre tabindex="0"><code>plug -s my-service:5000:5000 my-service --cert=/etc/cert/tls.crt --key=/etc/cert/tls.key</code></pre>
    <p>
      plug sees the two paths, finds them under the service's mounts, and your process opens the
      files the service has, served live. The session says how many arguments it replaced.
    </p>
    <p>
      A path inside <code>sh -c '…'</code> is the shell's string, not an argument: use the
      variable there.
    </p>

    <h3 id="pod-paths-in-files">A pod path written in a file</h3>
    <p>
      A certificate at <code>/etc/tls/tls.crt</code> is as often written in a configuration file
      as on a command line, because the pod always has it there. plug looks through the files of
      the directory you run in, and through the configuration files the service itself mounts,
      for the paths it serves, and gives your process the served path
      <strong>without writing any file of yours</strong>. In this order:
    </p>
    <ul>
      <li>
        <strong>the file names a variable</strong>:
        <code>$&#123;TLS_CERT:/etc/tls/tls.crt&#125;</code>, the shell's
        <code>$&#123;TLS_CERT:-/etc/tls/tls.crt&#125;</code>, or a <code>.env</code> line
        <code>TLS_CERT=/etc/tls/tls.crt</code>. plug sets <code>TLS_CERT</code> before your command
        starts;
      </li>
      <li>
        <strong>the file is a framework's configuration</strong>: plug builds the variable that
        overrides the key and sets it. <code>server.ssl.certificate</code> in an
        <code>application.yml</code> or <code>.properties</code> becomes
        <code>SERVER_SSL_CERTIFICATE</code> (Spring Boot, Quarkus, Micronaut), and
        <code>Kestrel:Certificates:Default:Path</code> in an <code>appsettings.json</code> becomes
        <code>Kestrel__Certificates__Default__Path</code> (.NET). A profile's file or document
        counts when that profile runs;
      </li>
      <li>
        <strong>your command names the file</strong> (<code>nginx -c conf/nginx.conf</code>,
        <code>--config=app.toml</code>, a variable whose value is the file): your command is given
        a copy with the paths replaced, in a temporary directory removed with the session.
      </li>
    </ul>
    <p>
      A variable that is already set is never replaced, yours or the service's, and
      <code>--no-repoint</code> leaves everything as written. The session says each one: the file,
      the line, the variable it set or the copy it made.
    </p>
    <p>
      What is left is <strong>said, not guessed</strong>: a path in source code, an element of a
      list in a Spring Boot configuration (a variable there would replace the whole list), a
      configuration read from a fixed place by a tool plug has no variable for. The session gives
      the file, the line and where the path is served on your machine, and names every mounted
      path that nothing names at all, so a missing file is never a mystery. Three limits to know:
      a <code>.env</code> loaded in override mode puts the pod's path back; a copied configuration
      that includes other files by a relative path no longer finds them; and a configuration
      edited during the session is read again at the next one. To run a process whose paths are
      fixed in its code unchanged, use <code>--dockerrun</code>: in the container, the service's
      files are at the pod's paths.
    </p>
    <div class="table-scroll" role="region" aria-label="What plug does with each kind of file" tabindex="0">
    <table>
      <thead>
      <tr>
        <th scope="col">what the file is</th>
        <th scope="col">which files</th>
        <th scope="col">what plug does</th>
      </tr>
      </thead>
      <tbody>
      <tr>
        <td>any file naming a variable</td>
        <td>any file of the directory you run in</td>
        <td>sets the variable named in <code>$&#123;NAME:/path&#125;</code> or <code>$&#123;NAME:-/path&#125;</code></td>
      </tr>
      <tr>
        <td>dotenv</td>
        <td><code>.env</code>, <code>.env.local</code>, <code>.env.<em>name</em></code></td>
        <td>sets the variable of the line</td>
      </tr>
      <tr>
        <td>Spring Boot, Quarkus, Micronaut</td>
        <td>
          <code>application.yml</code>, <code>.yaml</code>, <code>.properties</code>, and
          <code>application-<em>profile</em></code> when that profile runs
        </td>
        <td>
          sets the key in capitals, every other character as <code>_</code>:
          <code>app.tls.key-store</code> is <code>APP_TLS_KEY_STORE</code>
        </td>
      </tr>
      <tr>
        <td>.NET</td>
        <td>
          <code>appsettings.json</code>, and <code>appsettings.<em>Environment</em>.json</code>
          when that environment runs (<code>Production</code> when none is set)
        </td>
        <td>
          sets the key with <code>__</code> between its parts, an array's index included:
          <code>Tls__Stores__0__Cert</code>
        </td>
      </tr>
      <tr>
        <td>a configuration file your command names</td>
        <td>
          <code>.conf</code> <code>.cfg</code> <code>.cnf</code> <code>.ini</code>
          <code>.yml</code> <code>.yaml</code> <code>.json</code> <code>.toml</code>
          <code>.properties</code> <code>.xml</code> <code>.config</code> <code>.hcl</code>
          <code>.env</code>
        </td>
        <td>gives your command a copy with the paths replaced</td>
      </tr>
      <tr>
        <td>anything else</td>
        <td>source code, a list in a Spring Boot configuration, a file nothing names</td>
        <td>says the file, the line and where the path is served</td>
      </tr>
      </tbody>
    </table>
    </div>
    <p>
      A project is Quarkus or Micronaut when its <code>pom.xml</code> or
      <code>build.gradle</code> names it, and Spring Boot otherwise.
      <code>--no-env=NAME</code> keeps plug from setting that variable, and a path under a mount
      left out with <code>--no-mount</code> is not looked for.
    </p>
    <p>
      plug does not read: build and dependency directories (<code>target</code>,
      <code>build</code>, <code>dist</code>, <code>node_modules</code>, <code>vendor</code>,
      <code>bin</code>, <code>obj</code>…), <code>src/test</code>, documentation
      (<code>.md</code>, <code>.txt</code>, <code>.html</code>), lock files, a
      <code>Dockerfile</code>, a Compose file, a Kubernetes manifest, or a file over 1&nbsp;MiB.
      On a very large project it stops after 20,000 files or two seconds, and says so.
    </p>

    <h3>Its volumes, live</h3>
    <app-pausable>
    <div class="diagram">
      <picture>
        <source media="(prefers-reduced-motion: reduce)" srcset="assets/mount-diagram-still.png" />
        <img src="assets/mount-diagram.svg" width="900" height="511" loading="lazy" alt="A workload's volume in two animated rounds: the deployed api mounts its PVC or volume and reads and writes it; then plug parks api, a plug helper mounts the same claim, and your local api writes a file that travels through the SSH tunnel and the agent to the helper, which writes it on the real volume." />
      </picture>
    </div>
    </app-pausable>
    <p class="cap">
      The claim on the storage, a PVC or a volume, stays where it is. While your session lives,
      the container that stands in for the workload mounts it, and what your process reads and
      writes goes through the tunnel and the agent to that container: its files are the real
      volume, <strong>nothing is copied</strong>. When the session ends, the workload gets its
      claim back.
    </p>
    <p>
      It serves the service's secret and config files the same way, read-only. On Kubernetes a certificate renewed
      or a token rotated during your session reaches your process as it would the workload, and
      none of it is written to your disk. A workload you only borrow from, with
      <code>--env-of</code> or <code>--mount</code>, keeps running: a helper of plug's, beside it,
      serves the same.
    </p>

    <h3>What it asks of your machine</h3>
    <p>
      Nothing in your application: no proxy setting, no library, no rewritten URL, whatever the
      language or the runtime. plug itself needs a system permission to route the cluster's names,
      granted <strong>once, at install</strong>; after that <code>plug &lt;cmd&gt;</code> runs as
      you. In the cluster, the agent is the only thing deployed.
    </p>

    <h3>A session cleans up after itself</h3>
    <p>
      Everything plug sets up belongs to the session: the name it serves, the service it stopped,
      what stands in for it. They go when your command ends. If your machine disappears instead,
      the agent puts things back itself, within a few minutes: it gives up on a connection that
      has gone silent after about a minute and a half, and once a minute it restores what a
      session that no longer answers had stopped. And a connection that drops, a
      laptop that sleeps, a VPN that reconnects, an agent that restarts, is re-established without
      restarting your command.
    </p>

    <h3>Names that are not the cluster's</h3>
    <p>
      A name the cluster does not know is forwarded to the nameservers your machine already used,
      read from the system (<code>scutil</code> on macOS, the former <code>resolv.conf</code> on
      Linux, the adapter table on Windows) and ranked the way the OS ranks its interfaces, so a
      corporate VPN's resolver comes first. plug follows them through the session: a VPN connected
      or dropped, another network joined. <code>plug doctor</code> shows where lookups go now:
    </p>
    <app-code lang="text">✓ dns forwarding   forwarding dotted names to 10.8.0.1:53, 192.168.1.1:53</app-code>
    <p>
      With none found, plug falls back to a public resolver and says so: public names keep working,
      internal ones do not resolve, and those lookups leave your network.
    </p>

    <h3>What it does not carry</h3>
    <p>
      TCP to a name. UDP, QUIC and ping are not carried (most clients fall back to TCP), and neither
      is a hard-coded IPv6 literal; a service reached by its name is always fine.
    </p>

    <h3>Several clusters at once</h3>
    <p>
      Two terminals can be plugged into two different clusters at the same time,
      <code>plug -p a</code> and <code>plug -p b</code>, each resolving the same service names to
      its own cluster. See <a routerLink="/profiles">Profiles</a>.
    </p>

    <h3>For an AI coding agent</h3>
    <p>
      <code>plug mcp</code> serves what plug knows to an agent, as tools with structured answers
      rather than prose for a person: which clusters this machine knows, what <code>doctor</code>
      finds and the exact remedy, the environment a deployed workload runs with, whether a name
      exists. An agent that reads "the pod's variables came through empty because the role lacks
      <code>pods/exec</code>" can fix that; one that reads a wall of text guesses. It is the
      launcher itself, over stdio, so nothing listens on a port and every cluster's version is
      handled the way it already is.
    </p>

    <h3>Going further</h3>
    <p>
      The mechanics, how names are captured, what the permission is on each OS, how flows are kept
      apart, are in <a routerLink="/under-the-hood">Under the hood</a>. What the agent may do in
      your cluster, and who may reach it, is in the <a routerLink="/security">Security model</a>.
    </p>
  `,
})
export class HowItWorksComponent {}
