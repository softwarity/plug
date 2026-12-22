import { Component } from '@angular/core';
import { RouterLink } from '@angular/router';
import { CodeComponent } from '../code/code.component';

@Component({
  selector: 'app-continuous-deployment',
  imports: [CodeComponent, RouterLink],
  template: `
    <h2>Continuous deployment &amp; GitOps</h2>

    <p>
      If your cluster is driven by a continuous-deployment controller - <strong>Argo CD</strong>,
      <strong>Flux</strong>, <strong>Rancher Fleet</strong>, <strong>Crossplane</strong> - there is
      one interaction with plug worth knowing about. It concerns <code>-s</code> on a name that is
      already <strong>deployed</strong>; consuming cluster services, and serving a name nobody
      deployed, are untouched.
    </p>

    <h3>What plug changes, and what a controller does about it</h3>
    <p>
      A controller's job is to keep the cluster equal to what a repository declares. For the length
      of a session, plug edits one object: the <strong>Deployment</strong> or
      <strong>StatefulSet</strong> behind the name, whose pods it replaces with a stand-in
      (<a routerLink="/kubernetes" fragment="stand-in">what that is</a>). The Service is not
      touched. In the workload, plug <strong>adds</strong> an init container, a volume and an
      annotation, which a controller leaves alone since the repository does not declare them, and
      sets the container's <code>command</code>. So everything comes down to one question:
      <strong>does your chart declare <code>command</code>?</strong>
    </p>
    <table>
      <thead>
        <tr><th scope="col">Your chart</th><th scope="col">What happens</th><th scope="col">What to set</th></tr>
      </thead>
      <tbody>
        <tr>
          <td>does not declare <code>command</code>: the image's own runs</td>
          <td>The session holds through every sync, self-heal on. The application stays
            <em>Synced</em>.</td>
          <td><strong>nothing</strong></td>
        </tr>
        <tr>
          <td>declares <code>command</code></td>
          <td>The controller puts it back within seconds. plug says so, with the reason.</td>
          <td>the rule below</td>
        </tr>
      </tbody>
    </table>
    <p>
      <code>args</code> are left as they are, so a chart that only declares <code>args</code> is in
      the first line. A new image deployed during a session is taken in: the stand-in stays, and
      the new version is what comes back at the end.
    </p>

    <h3>How it shows up</h3>
    <p>When the controller took the workload back, the session says it, at the start or later on:</p>
    <app-code lang="text">[plug] WARNING orders: the deployed workload is back and runs beside this session: the workload's
own command was put back by what manages it (Argo CD, Flux...): tell it to leave what the field
manager "plug" writes</app-code>
    <p>
      The workload is then exactly what the repository says, and it runs: it consumes its queues
      and answers its name. plug tries to serve the name another way, through the Service, which
      holds only where the controller leaves the Service alone. Set the rule rather than
      count on it.
    </p>

    <h3>Confirming it</h3>
    <p>
      Look at the annotations and labels on the workload
      (<code>kubectl describe deploy &lt;name&gt;</code>, or <code>d</code> on it in k9s):
    </p>
    <table>
      <thead>
        <tr><th scope="col">Controller</th><th scope="col">What to look for</th></tr>
      </thead>
      <tbody>
        <tr><td>Argo CD</td><td><code>argocd.argoproj.io/tracking-id</code> (annotation) or
          <code>app.kubernetes.io/instance</code> (label)</td></tr>
        <tr><td>Flux</td><td><code>kustomize.toolkit.fluxcd.io/name</code>,
          <code>helm.toolkit.fluxcd.io/name</code></td></tr>
        <tr><td>Rancher Fleet</td><td><code>fleet.cattle.io/bundle-name</code></td></tr>
        <tr><td>Crossplane, operators</td><td><code>crossplane.io/composite</code>, or an
          <code>ownerReferences</code> entry with <code>controller: true</code></td></tr>
      </tbody>
    </table>
    <div class="callout">
      <strong>Two false leads.</strong> <code>app.kubernetes.io/managed-by: Helm</code> on its own
      means nothing here - Helm acts on an upgrade and does not reconcile, so a chart-deployed
      workload needs no rule. And <code>app.kubernetes.io/instance</code> is a standard
      Kubernetes label that Helm sets on everything; it only indicates Argo CD when Argo is
      configured to track by label, so the annotation is the reliable signal.
    </div>

    <h3 id="argo-cd">Argo CD</h3>
    <p>
      Tell the Application to leave what plug writes alone. The API server records who wrote each
      field, and plug writes under the name <code>plug</code>:
    </p>
    <app-code lang="yaml">spec:
  ignoreDifferences:
    - group: apps
      kind: Deployment        # and a second entry for StatefulSet if you have some
      managedFieldsManagers: [plug]
  syncPolicy:
    syncOptions:
      - RespectIgnoreDifferences=true</app-code>
    <p>
      <strong>Both parts are needed.</strong> The first keeps self-heal from undoing the session;
      without the second, any other sync of the application, a commit that has nothing to do with
      this workload, writes the command back.
    </p>
    <p>
      The rule costs nothing between sessions: when one ends, plug puts the fields back under
      another name, so nothing is <code>plug</code>'s any more and the next change of
      <code>command</code> in git is deployed as ever. That is why it names plug rather than the
      field: a rule on <code>.spec.template.spec.containers[].command</code> would hold back your
      own changes too.
    </p>
    <p>
      This lives in the <code>Application</code> object (a CRD, usually in the <code>argocd</code>
      namespace), <strong>not in the chart</strong>. On a cluster where plug is used routinely, the
      first part can be set once for every application in the <code>argocd-cm</code> ConfigMap; the
      sync option stays per Application:
    </p>
    <app-code lang="yaml">apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cm
  namespace: argocd
data:
  resource.customizations.ignoreDifferences.apps_Deployment: |
    managedFieldsManagers: [plug]
  resource.customizations.ignoreDifferences.apps_StatefulSet: |
    managedFieldsManagers: [plug]</app-code>
    <div class="callout">
      <strong>Coming from plug 2.x?</strong> The rule was on the <code>Service</code>
      (<code>/spec/selector</code>, <code>/spec/ports</code>), which plug no longer edits for a
      Deployment or a StatefulSet: remove it, or keep it for the names whose workload is something
      else (a DaemonSet, a bare pod), which plug still serves by repointing their Service.
    </div>
    <p>
      The Argo CD cases of this page, a chart without <code>command</code>, one with it and the
      rule, one with it and no rule, are played against a real Argo CD with self-heal on every push
      of plug.
    </p>

    <h3>Flux</h3>
    <p>
      Not played in plug's CI: what follows is Flux's documented behaviour applied to what plug
      writes. Flux applies server-side, which leaves the fields it does not declare to whoever
      wrote them, so a chart without <code>command</code> should need nothing. For one that
      declares it, Flux takes the instruction <strong>on the resource itself</strong>, so here the
      chart <em>is</em> the right place:
    </p>
    <app-code lang="yaml">metadata:
  annotations:
    kustomize.toolkit.fluxcd.io/reconcile: disabled</app-code>
    <p>
      This is broader than Argo's rule: Flux stops reconciling the whole object, image included,
      until the annotation is removed. It can be set for a session
      (<code>kubectl annotate deploy orders kustomize.toolkit.fluxcd.io/reconcile=disabled</code>)
      or carried by the <code>Kustomization</code> with <code>spec.patches</code>.
    </p>

    <h3>Rancher Fleet</h3>
    <p>
      Not played in plug's CI either. Fleet only puts a drifted object back when the bundle asks
      for it (<code>correctDrift.enabled: true</code>); otherwise it shows the bundle as
      <em>Modified</em> during the session. To keep it quiet, compare without the command, in
      <code>fleet.yaml</code>:
    </p>
    <app-code lang="yaml">diff:
  comparePatches:
    - apiVersion: apps/v1
      kind: Deployment
      name: orders
      namespace: my-namespace
      operations:
        - op: remove
          path: /spec/template/spec/containers/0/command</app-code>

    <h3>Crossplane and bespoke operators</h3>
    <p>
      When a workload is managed as a Crossplane <code>Object</code>, switching that resource to
      <code>managementPolicies: ["Observe"]</code> stops it being re-applied. An operator written
      in-house rarely offers an equivalent: there, the options are to suspend the operator for the
      duration, or to serve a name it does not own.
    </p>

    <h3>After a session</h3>
    <p>
      The workload is put back field by field from a receipt plug left on it, by the session as it
      ends, or by the agent when the session disappears without a word (a closed laptop, a
      <code>kill -9</code>), within a minute or so. What the controller deployed in the meantime is kept.
    </p>

    <p>
      Details of what <code>-s</code> does per orchestrator are on the
      <a routerLink="/kubernetes">Kubernetes</a> and <a routerLink="/swarm">Swarm</a> pages; other
      symptoms are covered under <a routerLink="/troubleshooting">Troubleshooting</a>.
    </p>
  `,
})
export class ContinuousDeploymentComponent {}
