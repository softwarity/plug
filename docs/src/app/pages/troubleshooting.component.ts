import { Component } from '@angular/core';
import { RouterLink } from '@angular/router';
import { CodeComponent } from '../code/code.component';

@Component({
  selector: 'app-troubleshooting',
  imports: [CodeComponent, RouterLink],
  template: `
    <h2>Troubleshooting</h2>

    <p>
      First reflex, always: <code>plug doctor</code>. It checks everything plug touches and prints
      the remedy next to each finding - and can open a pre-filled (redacted) GitHub issue if you
      want to report one. It also lists the sessions running on this machine that serve a name,
      with the command and the PID of each, and whether each name answers right now: through the
      cluster, and on your machine. See <a routerLink="/cli">the CLI reference</a>.
    </p>
    <app-code lang="bash">plug doctor</app-code>

    <h3>The agent container will not start</h3>
    <p>
      It prints what it is missing and exits: no Docker socket mounted, or no Kubernetes RBAC. That
      is deliberate. plug is deployed to plug services into the cluster, and creating a name takes
      that access - an agent that cannot do it would look healthy right up to your first
      <code>-s</code>. Add the mount (or apply <code>plug-k8s.yaml</code>) and redeploy; the message
      carries the exact stack-file lines.
    </p>

    <h3><code>-s</code> starts instantly, then warns that nothing reached the name</h3>
    <p>
      The mapping is armed the moment your command starts - proving the path end to end takes as
      long as the cluster needs to schedule the name (seconds, sometimes a minute on a loaded Swarm),
      and that wait is not charged to your command. The proof runs in the background and only speaks
      up if it fails.
    </p>
    <p>
      When it does, the name never carried traffic. Look cluster-side, where the message points:
      <code>docker service ps plug-sp-&lt;name&gt;</code> or <code>kubectl get svc &lt;name&gt;</code>.
      A signpost stuck in <em>Preparing</em>, a task restarting in a loop, or another workload
      holding the name all look like this. The session keeps running, so a name that comes up late
      still works, and <code>plug doctor</code>, from another terminal, says when it does.
    </p>
    <p>
      One cause hides better than the others: if the cluster is driven by a continuous-deployment
      controller (<strong>Argo CD</strong>, <strong>Flux</strong>, <strong>Fleet</strong>), it can
      put the workload back under your session, which then says so: the deployed one is running and
      answers in your place. <a routerLink="/continuous-deployment">CD &amp; GitOps</a>
      covers how to recognise it and what to configure.
    </p>

    <p>
      If every launch sits at the slow end, the cause is usually the daemon rather than plug: a Swarm
      manager carrying a long history of dead tasks and stopped containers schedules noticeably
      slower. <code>docker system prune</code> and a restart bring it back down.
    </p>

    <h3>After switching between the deployed service and your session, the app lags behind</h3>
    <p>
      You stop a session and the deployed service takes the name back - or the other way around -
      and for a while the app answers errors, then comes back "by itself". Nothing is broken:
      somewhere between the caller and the name, <strong>a cache is holding on to the old
      address</strong>. This shows up mostly after several switches in a row, or after
      <code>plug update</code> rolled the agent. Callers that keep connections open - an API
      gateway, typically - hold on the longest.
    </p>
    <p>
      Two ways out: <strong>wait a little</strong> (the cache expires on its own), or refresh the
      caller and reconnect instantly:
    </p>
    <app-code lang="bash">docker service update --force your-gateway</app-code>
    <p>
      On <strong>Kubernetes</strong> this does not happen: the Service is the same object
      throughout, so the address behind the name survives the switch - see
      <a routerLink="/kubernetes">the Kubernetes page</a>.
    </p>

    <h3>Your process does not find a file the service mounts (<code>/etc/…</code>: no such file)</h3>
    <p>
      plug serves the service's files and replaces their pod paths where it can: in the service's
      variables, in your command's arguments, and for a path written in a configuration file,
      through the variable that file or its framework reads. A path written in source code, or in
      a configuration plug has no variable for, is not replaced, and on your machine nothing is
      there. The session says so before your command starts: a line that ends
      <code>is left as written</code> gives the file, the line and where the path is served, and a
      line that begins <code>nothing names</code> gives each mounted path that no variable, no
      argument and no file of the project names.
    </p>
    <p>
      Read the path from a variable (<code>$&#123;TLS_CERT:/etc/tls/tls.crt&#125;</code> in a
      configuration, <code>process.env.TLS_CERT</code> in code), or pass the file on the command
      line with the pod's path (<code>--cert=/etc/tls/tls.crt</code>), and plug replaces it; or
      run under <code>--dockerrun</code>, where the container has the pod's paths. See <a routerLink="/how-it-works" fragment="pod-paths">The pod's files: name them in
      your command</a>.
    </p>

    <h3>macOS: "macOS refuses access to network volumes for …"</h3>
    <p>
      The service's files and volumes reach your Mac as a network volume, and macOS lets an app
      read a network volume only once you allow it. The permission belongs to the app you run plug
      from, not to plug: everything started from a terminal inside Zed, VS Code or IntelliJ reads
      the files as that editor. Terminal asks the first time; an editor that was refused once, or
      never asked, is refused without a word.
    </p>
    <p>
      plug checks right after mounting and stops there, before it takes the service over, naming
      the app. Turn on <strong>Network Volumes</strong> for that app under System Settings &gt;
      Privacy &amp; Security &gt; Files and Folders (plug opens the page when you are at the
      terminal) and run plug again. If it is still refused, quit the app and reopen it.
    </p>

    <h3>Your command crashed mid-session - is it plug?</h3>
    <p>
      When the process you launched dies on its own (a dev server tripping over its own build
      cache is a classic - an Angular one recovers with <code>rm -rf .angular/cache</code>), plug
      is just the messenger: it closes the session cleanly and the deployed service takes the name
      back. Telling them apart is easy - plug's own lines are prefixed <code>[plug]</code>;
      a stack trace from your runtime (node, java, python…) is your app's. Relaunch your command
      and the name is yours again.
    </p>

    <h3>"<code>&lt;name&gt;</code> is already exposed by another live session"</h3>
    <p>
      One name, one live session - so a second <code>-s</code> on a name someone is still serving
      is refused rather than silently taking it over. The usual culprit is a session of your own
      you can no longer see: <strong>closing an editor takes its terminal panes away without
      killing what ran in them</strong>, so the session stays alive, invisible, and reachable by no
      window. When the holder is one of yours, plug shows you what it is and offers to free it:
    </p>
    <app-code lang="text">[plug] that name is served by another session of yours:
        PID 24939, started 12m ago
        dir: /home/you/projects/web
        cmd: -s web:8080:PORT npm run dev
[plug] stop it and take the name? [Y/n]:</app-code>
    <p>
      Answering yes asks that session to stop - its command ends, the name is released and
      <strong>whatever it had parked is restored</strong> - then yours takes the name. The question
      is only asked when the recorded session really is the holder, so a stale record can never
      point it at an unrelated process; and only ever at a session of your own, since the record
      lives in your own <code>~/.plug</code>.
    </p>
    <p>
      With <strong>no terminal to ask on</strong> - a script, a CI job - nothing is stopped and the
      refusal is simply reported. Same when the holder is elsewhere: it is on another machine or
      another account, and the name frees itself when that session ends.
    </p>
    <p>
      <strong>There is no permanent lock.</strong> A name is held only while its session's forward
      still answers, so a session killed outright frees it within seconds, and a laptop that sleeps
      frees it once the keepalive gives up. If that laptop comes back and you have taken the name
      meanwhile, its own teardown leaves yours alone.
    </p>

    <h3>My session is over and the deployed service has not come back</h3>
    <p>
      A session on a deployed name stops the workload, and its clean exit puts it back. The exit
      can fail to reach the agent - the likeliest moment is a network that has just gone, which is
      exactly when you hit Ctrl-C - and plug says so on the way out:
      <em>"could not release &lt;name&gt; - anything this session parked is STILL parked"</em>.
    </p>
    <p>
      Nothing to do. The agent sweeps once a minute, asks whether the session holding each parked
      workload still answers, and restores the ones whose session is gone. Give it a minute or two.
      If it stays parked past that, the agent is older than this behaviour and only its restart
      runs the sweep: <code>kubectl rollout restart deploy/plug</code>, or
      <code>docker service update --force</code> on Swarm - then <code>plug update</code> so it does
      not happen again.
    </p>
    <p>
      <strong>Kubernetes with a GitOps controller</strong> (Argo CD, Flux): where the chart
      declares the container's <code>command</code>, a controller that self-heals puts the workload
      back under your session, which says so. That is the safe failure. One rule lets sessions
      hold: <a routerLink="/continuous-deployment">CD &amp; GitOps</a>.
    </p>

    <h3>My process's logs do not show up in the collector</h3>
    <p>
      While you serve a deployed name, your command's output is also the log of the container that
      stands in for it, so check there first: <code>kubectl logs deploy/&lt;name&gt;</code>,
      <code>docker service logs &lt;service&gt;</code>, or
      <code>docker logs plug-sp-&lt;name&gt;</code> on Compose. Nothing there means
      <code>--no-logs</code>, an agent older than 3.0, a program that writes its logs to a file, or a
      session that said the deployed workload runs beside it. The lines are there but not in the
      collector: it selects on something the stand-in does not have, a container name on Compose
      for instance, where a label is what follows. Several names served at once: the output goes to
      the first one. A connection that drops for a while can lose lines; the session says so once,
      and your command is never slowed down for it.
    </p>

    <h3>A name that exists nowhere answers "unknown host"</h3>
    <p>
      That is intended (since 2.2): plug asks the cluster before answering, so a typo or a
      not-yet-deployed service fails fast and clearly, instead of timing out on a phantom address.
      If the name should exist, check the service is deployed - or served by a running
      <code>-s</code> session.
    </p>
  `,
})
export class TroubleshootingComponent {}
