import { Component } from '@angular/core';
import { RouterLink } from '@angular/router';
import { CodeComponent } from '../code/code.component';
import { FileComponent } from '../file/file.component';

@Component({
  selector: 'app-agent-kubernetes',
  imports: [CodeComponent, RouterLink, FileComponent],
  template: `
    <h2>Kubernetes and OpenShift</h2>

    <p>
      The <a routerLink="/swarm">same agent image</a> runs on Kubernetes - a small pod
      running one static Go binary and nothing else, no shell, sitting inside the cluster and dialing services on the CLI's
      behalf.
      Nothing Kubernetes-specific is baked in; only the way you deploy and reach it differs.
    </p>

    <h3>Deploy</h3>
    <p>
      Apply <a href="https://github.com/softwarity/plug/blob/main/deploy/plug-k8s.yaml"
      target="_blank" rel="noopener">deploy/plug-k8s.yaml</a> in the target namespace. No subnet or
      CIDR is needed - the agent resolves service names via CoreDNS from inside
      the cluster, exactly like on Swarm.
    </p>
    <p>The full manifest - copy it or download <code>plug-k8s.yaml</code>, then apply:</p>
    <app-file src="assets/plug-k8s.yaml" download="plug-k8s.yaml" [preview]="14" [maxLines]="22" />
    <app-code lang="bash">kubectl -n my-namespace apply -f plug-k8s.yaml</app-code>
    <p>
      To let in only the developers a member accepts, uncomment <code>PLUG_ADMISSION: invite</code>
      in the manifest before applying it: the members live in the <code>plug-members</code> Secret
      the same file creates. How it works, and how to reset it, under
      <a routerLink="/security" fragment="admission">admission by approval</a>.
    </p>

    <h3>What the Role grants, rule by rule</h3>
    <p>
      One namespace-scoped Role, and every rule in it has a feature behind it. <strong>Apply the
      manifest as a whole, and re-apply it when you upgrade the agent</strong>: <code>plug update</code>
      moves the image and never the manifest, so a rule a newer agent needs is missing until you do -
      the agent says which at boot, and <code>plug doctor -p &lt;profile&gt;</code> says it from your
      terminal, with the one-line <code>kubectl patch</code> that grants that rule alone. If you deploy
      the agent through your own chart, mirror these rules there.
    </p>
    <div class="table-scroll" role="region" aria-label="What the Role grants, rule by rule" tabindex="0">
    <table>
      <thead><tr><th scope="col">Rule</th><th scope="col">Why</th><th scope="col">Since</th><th scope="col">Without it, <code>doctor</code> says</th></tr></thead>
      <tbody>
        <tr><td><code>services</code> get, list, create, delete, update, patch</td><td><code>-s</code> creates the Service carrying the name and deletes it after; one whose workload is neither a Deployment nor a StatefulSet is repointed, and restored.</td><td>always</td><td>the agent refuses to start</td></tr>
        <tr><td><code>endpoints</code> get, create, update, delete</td><td>a served name points at the ONE agent pod holding the session, through Endpoints the agent writes (no selector).</td><td>2.12.0</td><td>"endpoints grant"</td></tr>
        <tr><td><code>discovery.k8s.io/endpointslices</code> list, deletecollection</td><td>a taken-over Service keeps the EndpointSlice Kubernetes built for its pod; kube-proxy routes over every slice, so without this half the requests still reach the deployed pod. The agent deletes it at park.</td><td>2.20.1</td><td>"endpointslices grant", and "taken-over names" still doubled</td></tr>
        <tr><td><code>apps/deployments</code>, <code>apps/statefulsets</code> get, list, patch</td><td><code>-s</code> on a deployed name puts a stand-in in place of the workload's pods, and puts the workload back (<a routerLink="/kubernetes" fragment="stand-in">below</a>). <code>plug update</code> also rolls the agent's own Deployment so the node re-pulls the tag.</td><td>3.0.0 (<code>deployments</code> 2.9)</td><td>"kubernetes RBAC"; the pods keep running and the Service is repointed instead</td></tr>
        <tr><td><code>pods</code> get, list · <code>pods/exec</code> get, create</td><td>a plugged process inherits the workload's environment (<code>exec cat /proc/1/environ</code>, or in the plug pod for an image with no shell).</td><td>2.16.0</td><td>"exec grant"</td></tr>
        <tr><td><code>secrets</code> get, patch, on <code>plug-members</code> only</td><td>an agent deployed with <code>PLUG_ADMISSION=invite</code> keeps its members in that Secret, which the manifest creates empty (<a routerLink="/security" fragment="admission">admission by approval</a>). Unused otherwise.</td><td>2.26.0</td><td>an invite agent refuses to start</td></tr>
        <tr><td><code>pods</code> create, delete · <code>persistentvolumeclaims</code> get</td><td>the plug pod (below): a clone of the workload serves its volumes and its Secret, ConfigMap and token files over SMB for the session, and reads a workload whose image has no shell; a claim is read to refuse a ReadWriteOncePod one with the reason.</td><td>2.20.0</td><td>"mount grant"</td></tr>
      </tbody>
    </table>
    </div>

    <h3 id="stand-in">The stand-in: what takes a deployed workload's place</h3>
    <p>
      <code>plug -s orders:80:3000 npm start</code>, and <code>orders</code> is deployed: for the
      session, plug edits its Deployment (or StatefulSet) so that its pods run
      <strong>plug's binary instead of the application</strong>. Same object, same name, same
      labels, same image, same volumes, same service account; an init container brings the binary,
      and the container's <code>command</code> starts it. The Service is not touched.
    </p>
    <ul>
      <li><strong>The application is stopped.</strong> It consumes no queue, runs no cron, writes
        nothing: your process is the only <code>orders</code> there is.</li>
      <li><strong>Its requests come to you</strong>, on every port you serve, through its own
        Service.</li>
      <li><strong>Its files and volumes are served to you</strong> from there, live, the volumes
        read-write.</li>
      <li><strong>Your process's output is the pod's log.</strong> What it writes on stdout and
        stderr goes to your terminal and to the container's own log, line for line, so whatever
        collects the logs of <code>orders</code>, an OpenTelemetry collector, Loki, an audit
        pipeline, receives yours under the same pod labels. <code>--no-logs</code> keeps it on your
        machine.</li>
    </ul>
    <p>
      Kubernetes rolls the change out as any other: a few seconds for the stand-in to start, plus the
      time the application takes to stop, which plug waits for before it starts your command. Its
      grace period (<code>terminationGracePeriodSeconds</code>) is respected. HTTP probes are
      answered by the stand-in, so the pod stays ready while you sit on a breakpoint.
    </p>
    <p>
      When your command ends, the workload is put back <strong>exactly as it was</strong>, from a
      receipt kept on the object itself; a new image deployed in the meantime is kept. If your
      machine disappears, the agent does it, within a minute or so. An agent that restarts
      during a session changes nothing for the stand-in: the session reaches it again.
    </p>
    <p>
      A name whose workload is something else (a DaemonSet, a bare pod), or one whose object a
      controller keeps putting back, is served the way it was before 3.0: its Service is repointed
      at the agent, its pods keep running, and the session says so.
    </p>

    <h3 id="plug-pod">The plug pod</h3>
    <p>
      For a workload that keeps running, one <code>--env-of</code> or <code>--mount</code> names
      without <code>-s</code>, the agent starts one pod beside it for the session: a
      <strong>clone</strong> of it.
      It runs the workload container's own image, pinned to the digest the workload runs, with its
      <code>env</code>, <code>envFrom</code>, its Secret, ConfigMap, projected and downwardAPI
      volumes, its service account, its uid, gid and <code>fsGroup</code>, on its node. Only the
      command differs: an init container copies plug's static binary into an
      <code>emptyDir</code>, and the pod runs that binary instead of the application, so nothing
      of the application starts.
    </p>
    <p>
      It serves, as one SMB share, the workload's PersistentVolumeClaims read-write and its
      Secret, ConfigMap, token and downwardAPI files read-only, at their paths. The kubelet keeps
      those files current in the clone as it does in the workload, so a rotated Secret or a
      renewed token reaches your process within about a minute, and nothing of them is written to
      your disk. The downwardAPI files carry the workload's values (its name, its labels, its
      limits). The clone lives as long as the session, and the agent's sweep removes it once the
      session stops answering. A machine that cannot mount the share, or a clone that cannot
      start, ends the session before the takeover and says why: nothing is copied in its place.
    </p>

    <h3 id="distroless">A workload with no shell</h3>
    <p>
      The environment of a workload is read in its running process
      (<code>exec cat /proc/1/environ</code>): the values it has, Secrets included, and no right to
      read a Secret is asked for. A <strong>distroless</strong> image has no <code>cat</code>. The
      agent then reads it in the plug pod, where the runtime has merged the ENV the image declares
      with the spec's, exactly as for the workload, and the kubelet has resolved
      <code>envFrom</code>, <code>$(VAR)</code> and <code>optional</code>. What describes the pod
      itself (a <code>fieldRef</code> such as <code>metadata.name</code> or
      <code>status.podIP</code>, a <code>resourceFieldRef</code>) is put back to the workload's
      value. A variable only the image sets to a path inside the image, such as the
      <code>SSL_CERT_FILE</code> of a distroless base, is left out: that file is not on your
      machine, and the session names it.
    </p>
    <p>
      When the session has nothing to serve, a clone named <code>plug-read-&lt;name&gt;</code> is
      started for the read alone and removed by the agent's sweep two minutes after its last use.
      A Secret the spec names that is not there, or an image that cannot be pulled, stops it, and
      the session says so in the kubelet's words. Nothing is added to the Role:
      <code>pods</code> create and <code>pods/exec</code> are the rules above. Without the right
      to create a pod, the variables come from the spec: literal values, <code>$(VAR)</code> and
      <code>fieldRef</code> resolved, Secret and ConfigMap references named, empty, and every
      <code>envFrom</code> source named as not applied.
    </p>

    <h3 id="openshift">OpenShift and OKD</h3>
    <p>
      The same manifest and the same Role, admitted by the default <code>restricted-v2</code> SCC
      with nothing to grant: the agent runs as the uid the cluster picks from the namespace's
      range, never root. It listens on 2222 inside its pod and keeps its state in a directory that
      uid can write, so it asks for no capability and pins no uid. CI runs it on MicroShift built
      from OKD at every commit, installs plug from it and opens sessions through it.
    </p>
    <p>
      The plug pod works under the same SCC, with nothing particular to it: it has one shape on
      every cluster. It runs as the workload: the workload's <code>runAsUser</code>,
      <code>runAsGroup</code>, <code>fsGroup</code> and <code>supplementalGroups</code>, and,
      when the spec names no uid, the <code>USER</code> its image declares, as for the workload;
      no capability, no privilege escalation, the runtime's seccomp profile. It listens on 1445
      and its Service answers on 445, the port the client is told. Files are written as the
      workload writes them, so what you save is what it reads back. On OpenShift and OKD that uid
      is one of the namespace's range, which is all the SCC asks of a pod that names its own; the
      same pod passes Pod Security <code>restricted</code> elsewhere. One case keeps two
      capabilities (<code>SETUID</code>, <code>SETGID</code>), which a restricted admission
      refuses: a workload whose spec does not say it runs as non-root, which may start as root;
      the server then writes as the owner of the volume's root.
    </p>

    <h3>Reaching it</h3>
    <ul>
      <li>
        <strong>NodePort</strong> - the manifest publishes one (default <code>32222</code>); point
        the <a routerLink="/profiles">profile</a> at any node's IP and that port.
      </li>
      <li>
        <strong><code>kubectl port-forward</code></strong> - an RBAC-gated tunnel with
        <strong>no exposed port</strong>: access is governed by each developer's own kubeconfig,
        which also softens the <a routerLink="/security">no-auth trade-off</a>.
      </li>
    </ul>
    <app-code lang="bash"># zero exposed port - the tunnel rides the API server, gated by your kubeconfig RBAC
kubectl -n my-namespace port-forward svc/plug 2222:2222</app-code>

    <div class="callout">
      Same agent, same contract: plug reaches only what the agent's namespace can resolve and route.
      Deploy it where the dev services live, and the rest of the cluster stays out of reach - see
      <a routerLink="/security">Security model</a>.
    </div>

    <h3>The name in the cluster</h3>
    <p>
      <code>plug -s &lt;name&gt;:&lt;cluster-port&gt;:&lt;local-port&gt; &lt;cmd&gt;</code> publishes the
      process in the cluster under a DNS name, for the lifetime of
      the session - <strong>no name pre-declared, no redeploy</strong>. On Kubernetes the name is a
      <strong>Service pointing at the agent pod that holds the session</strong>, and the agent
      creates and deletes it itself per session. It carries no selector: a selector would match
      every replica of the agent, while the session lives in exactly one pod, so the agent writes
      the Service's <strong>endpoints</strong> instead - one address, the right pod. The manifest
      above grants exactly what that needs (the rules are listed above, each with its reason); it is
      part of the one deploy, so
      <code>-s</code> works out of the box. Apply the manifest as a whole: an agent that cannot
      manage Services <strong>refuses to start</strong>, rather than come up looking healthy and
      fail on the first <code>-s</code>.
    </p>
    <p>
      A dev runs <code>plug -s service1:8081:4200 npm start</code> - pods calling
      <code>http://service1:8081</code> land on their machine's <code>:4200</code>, and the Service
      is gone when the session ends (leftovers from a crashed session are swept on agent restart).
      plug verifies the full path at startup; the port closes with the session. A Service name is
      unique, so unlike Swarm there is no DNS round-robin - if the real <code>service1</code> is
      deployed it already owns the name, and plug <strong>takes its place</strong>: its pods run the
      <a routerLink="/kubernetes" fragment="stand-in">stand-in</a> for the session, and the
      workload is <strong>put back when the session ends</strong>, even across an agent restart.
      The Service is the same object throughout, so its <strong>ClusterIP</strong> does not move:
      a cached DNS answer (a JVM caches ~30&thinsp;s) stays <em>valid</em> across the switch, and a
      keep-alive connection to the old pod ends with that pod. The
      <a href="https://github.com/softwarity/plug/blob/main/deploy/plug-k8s.yaml" target="_blank" rel="noopener">manifest</a>
      and the <a routerLink="/security">security model</a> spell out exactly what the grant allows.
    </p>

    <div class="callout">
      <strong>Cluster driven by Argo CD, Flux or Fleet?</strong> Nothing to set if your chart leaves
      <code>command</code> to the image. If it declares one, the controller puts it back, and one
      rule on the controller settles it - see
      <a routerLink="/continuous-deployment">CD &amp; GitOps</a>.
    </div>

    <p>
      The image, tags, how it also serves the CLI, and the under-the-hood notes are identical on
      every platform - see <a routerLink="/swarm">Swarm</a> for those.
    </p>
  `,
})
export class AgentKubernetesComponent {}
