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

    <h3>One rule: leave what plug writes alone</h3>
    <p>
      A controller's job is to keep the cluster equal to what a repository declares. For the length
      of a session, plug edits one object: the <strong>Deployment</strong> or
      <strong>StatefulSet</strong> behind the name, whose pods it replaces with a stand-in
      (<a routerLink="/kubernetes" fragment="stand-in">what that is</a>). The Service is not touched.
    </p>
    <p>
      The API server records who wrote each field, and everything plug writes is under the name
      <code>plug</code>. So there is one thing to tell the controller, whatever your chart declares:
      <strong>ignore what <code>plug</code> writes</strong>. Set it once, and there is no list of
      fields to keep up to date.
    </p>
    <div class="table-scroll" role="region" aria-label="What to set, by controller" tabindex="0">
    <table>
      <thead>
        <tr><th scope="col">Controller</th><th scope="col">What to set</th></tr>
      </thead>
      <tbody>
        <tr><td><a routerLink="/continuous-deployment" fragment="argo-cd">Argo CD</a></td>
          <td>that very rule, once for every application</td></tr>
        <tr><td><a routerLink="/continuous-deployment" fragment="flux">Flux</a></td>
          <td>an annotation that pauses the workload</td></tr>
        <tr><td><a routerLink="/continuous-deployment" fragment="fleet">Rancher Fleet</a></td>
          <td>nothing unless the bundle corrects drift; it has no such rule, only a list of fields</td></tr>
        <tr><td><a routerLink="/continuous-deployment" fragment="crossplane">Crossplane, operators</a></td>
          <td>observe the object, or suspend the operator</td></tr>
      </tbody>
    </table>
    </div>
    <p>
      A new image deployed during a session is taken in: the stand-in stays, and the new version is
      what comes back at the end.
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
    <div class="table-scroll" role="region" aria-label="What to look for, by controller" tabindex="0">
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
    </div>
    <div class="callout">
      <strong>Two false leads.</strong> <code>app.kubernetes.io/managed-by: Helm</code> on its own
      means nothing here - Helm acts on an upgrade and does not reconcile, so a chart-deployed
      workload needs no rule. And <code>app.kubernetes.io/instance</code> is a standard
      Kubernetes label that Helm sets on everything; it only indicates Argo CD when Argo is
      configured to track by label, so the annotation is the reliable signal.
    </div>

    <h3 id="argo-cd">Argo CD</h3>
    <p>
      Once for every application, in the <code>argocd-cm</code> ConfigMap
      (<code>configs.cm</code> in the values of the argo-cd Helm chart):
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
    <p>
      And in each <code>Application</code>, or in the <code>ApplicationSet</code> that makes them:
    </p>
    <app-code lang="yaml">spec:
  syncPolicy:
    syncOptions:
      - RespectIgnoreDifferences=true</app-code>
    <p>
      <strong>Both parts are needed.</strong> The first keeps self-heal from undoing the session;
      without the second, any other sync of the application, a commit that has nothing to do with
      this workload, undoes it. With both, the application stays <em>Synced</em> during a session.
    </p>
    <p>
      The rule costs nothing between sessions: when one ends, plug puts the fields back under
      another name, so nothing is <code>plug</code>'s any more and the next change in git is
      deployed as ever.
    </p>
    <p>
      To set it for one application only, the same rule goes in its <code>Application</code>, not in
      the chart:
    </p>
    <app-code lang="yaml">spec:
  ignoreDifferences:
    - group: apps
      kind: Deployment        # and a second entry for StatefulSet if you have some
      managedFieldsManagers: [plug]</app-code>
    <div class="callout">
      <strong>Coming from plug 2.x?</strong> The rule was on the <code>Service</code>
      (<code>/spec/selector</code>, <code>/spec/ports</code>), which plug no longer edits for a
      Deployment or a StatefulSet: remove it, or keep it for the names whose workload is something
      else (a DaemonSet, a bare pod), which plug still serves by repointing their Service.
    </div>
    <p>
      Played against a real Argo CD with self-heal on every push of plug, with the rule and
      without it.
    </p>

    <h3 id="flux">Flux</h3>
    <p>
      Not played in plug's CI: what follows is Flux's documented behaviour. Flux takes the
      instruction <strong>on the resource itself</strong>, so here the chart <em>is</em> the right
      place:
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

    <h3 id="fleet">Rancher Fleet</h3>
    <p>
      Not played in plug's CI either. Fleet only puts a drifted object back when the bundle asks
      for it (<code>correctDrift.enabled: true</code>): leave that off where plug is used, and the
      session holds; the bundle shows as <em>Modified</em> meanwhile. Fleet cannot be told to
      ignore a writer, only fields one by one, so a bundle that must correct drift lists those of
      your chart that plug changes, in <code>fleet.yaml</code>:
    </p>
    <app-code lang="yaml">diff:
  comparePatches:
    - apiVersion: apps/v1
      kind: Deployment
      name: orders
      namespace: my-namespace
      operations:             # only those your chart declares
        - op: remove
          path: /spec/template/spec/containers/0/command
        - op: remove
          path: /spec/template/spec/containers/0/startupProbe
        - op: remove
          path: /spec/template/spec/containers/0/readinessProbe
        - op: remove
          path: /spec/template/spec/containers/0/livenessProbe
        - op: remove
          path: /spec/template/spec/containers/0/lifecycle</app-code>

    <h3 id="crossplane">Crossplane and bespoke operators</h3>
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
