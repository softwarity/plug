# Live mount: the workload's volumes on your machine

The design and the working notes of the live mount, kept so that a problem
found later has its base: what was decided and why, how the pieces talk, what
was proven and how, where to look when something is off. The user-facing
description lives on the site (the CLI reference, Under the hood, Coverage,
the Kubernetes agent page) and in the release notes; this file is the one
behind them.

## What it does

A takeover (`-s`) or `--env-of` mounts every data volume of the workload - a
Docker volume, a bind, a Kubernetes PersistentVolumeClaim - on the developer's
machine, live and read-write, for the length of the session, without being
told which. Each volume lands under the session's temp directory at its
cluster path (`/tmp/plug-vol-XXXX/opt/geoserver/data_dir`), and the variables
that name that path are repointed there, so the process finds its data where
its environment says and knows nothing.

On Kubernetes the workload's FILES come the same way: its Secret, ConfigMap,
projected (a service account token for Vault, AWS, GCP) and downwardAPI
mounts are served live beside its volumes, by one clone of the workload per
session, as ONE share mounted once (see "The workload's share" below). What
the kubelet updates in the pod (a rotated Secret, a renewed token) is what
the process reads next. Compose and Swarm serve a service's secret and config
files the same way. The share is the only way these files reach the process:
one that cannot be started, reached or mounted ends the session before the
takeover, with the cause, and nothing is copied in its place.

`--no-mount` means "bring nothing of what the workload mounts": no volume
mounted, no file served nor copied; the variables and arguments naming those
cluster paths keep the pod's paths (the developer provides the files), and the
session says so in one line. `--no-mount=/a,/b` does the same for what is at
or under those paths, files and volumes alike. The copy is never what
`--no-mount` falls back to: it is only the automatic fallback when live
serving is impossible. `--mount [<name>:]<volume-or-path>[:<local>]` is the
explicit form, at the exact path, for a process that hard-codes one; it keeps
a helper per volume on every backend.

## The architecture, and the decisions behind it

```
process ─ OS's own SMB client ─ 127.0.0.1:<port> (plug's forward) ─ tunnel ─ agent ─ helper (SMB server, the volume at /mnt/vol)
```

- **A workload that is replaced needs no helper** (since 3.0). `-s` on a
  deployed name puts a stand-in in its place (`agent/standin*.go`): the
  workload's own object with plug's binary for a command, its volumes and files
  still mounted. The same SMB server runs in it, so everything below about the
  share holds, with one container instead of two. The helper is for a workload
  that keeps running (`--env-of`, `--mount`) and for one that cannot be
  replaced (a DaemonSet, a bare pod, one whose controller puts it back).
- **The helper is the agent's image** (`plug-agent mount-serve`, `agent/mountserve.go`),
  started beside the workload with the volume mounted: a container on the
  agent's network (Docker), a service on the overlay placed on the node of
  the workload's last task (Swarm), a pod pinned to the workload's node
  (Kubernetes). It serves one share behind one throwaway credential, with
  the SMB server compiled into plug-agent (github.com/softwarity/smbserver):
  no package in the image, no second process, no second image to pull or to
  mirror in a private registry. Mounting the PVC is what the workload does -
  normal, not a defect.
- **The client installs nothing.** It reaches the helper through the tunnel
  it already has - a `direct-tcpip` channel, what plug does for every cluster
  service - behind a local forward (`mountForward` in `cli/mount.go`), and
  mounts it with the SMB client the OS ships with: `mount_smbfs` on macOS,
  run as the user (no privilege; the mount is the user's), the kernel's cifs
  module on Linux through `mount(2)` with plug's `cap_sys_admin` (no
  cifs-utils). **Windows** has no forward: its redirector speaks to port 445
  only and a UNC path carries no port, so the share is reached BY NAME
  (`\\<helper>\vol`) through plug's own DNS - a fake address into the
  datapath, the tunnel, the helper - and `net use` maps it to a DRIVE LETTER
  (a free one from Z down for an automatic mount, `--mount /data:Y:` to name
  one; a directory needs the symlink privilege and says so). The helper
  answers a NAME on every backend for this: the container's alias, the Swarm
  service, and on Kubernetes a Service plug creates in front of the pod.
- **`--dockerrun`** mounts nothing on the host: Docker Desktop hangs on
  binding a network mount into its VM (seen, on macOS). The container gets a
  docker VOLUME of type cifs instead, created by plug, that the daemon's own
  kernel mounts through the forward plug keeps open (`host.docker.internal`
  on Desktop, the host's loopback on Linux). For the workload's share it is
  ONE volume, of which each file mount (read-only) and each data volume
  (read-write) is mounted at its cluster path (`--mount
  type=volume,volume-subpath=…,volume-nocopy`, Docker 26 or later): a
  directory or a single file alike. Removed with the container.
- **Why SMB, why not FUSE, why not NFS.** FUSE means a runtime to install on
  the workstation (fuse-t or macFUSE on macOS, WinFsp on Windows). NFS has
  no first-class client on Windows. SMB is native on all three, and the
  server side is plug's own, in the agent binary.
- **The credential is minted by the client**, not the agent, so a
  re-provision after a reconnect (a new liveness port, a new helper) keeps
  the OS's own SMB reconnection authenticating: the forward is retargeted at
  the new helper, the mount never moves.
- **Option B for the automatic mounts** (temp dir + repointed variables),
  the same shape the mounted secret files take, for the same reason: the
  exact path is not always creatable here (macOS seals its root, plug on
  Linux is not root). `--mount` gives the exact path when it is. The
  command's arguments follow the same rule as the variables: one that is a
  path under a volume, or the value after the first `=` of a `-option`,
  names the mount (`cli/workloadargs.go`; `--no-repoint` leaves them as
  written).
- **A path written in a file** (`cli/hardpaths.go`): no operating system
  shows a process another file at a path without a privilege or a private
  root, and mounting at the pod's path would make two sessions collide. So
  the answer is at the level of the configuration, and no file of the
  project is written: the variable the file names (`${NAME:default}`, a
  `.env` line) is set; the variable a framework reads over a key is built
  and set (Spring Boot, Quarkus, Micronaut, .NET, each rule observed on a
  running application); a configuration file the command names is handed
  over as a copy in a temporary directory. The rest is said, file and line.

## The workload's share (Kubernetes)

Why: the copy went stale. The kubelet updates a Secret, ConfigMap or
projected volume in a running pod (not a subPath one) and renews a projected
service account token, and a copy kept the first one. Worse, a token read in a
short-lived reader pod (the distroless path) is BOUND to that pod, and the API
refuses it once the pod is gone. And the copy left the workload's Secrets in
clear on the developer's disk.

```
process ─ OS SMB client ─ R (one mount) ─ forward ─ tunnel ─ agent ─ the clone: mount-serve on /.plug/live
                                                                       /.plug/live/etc/tls     Secret, readOnly
                                                                       /.plug/live/etc/app     ConfigMap, readOnly
                                                                       /.plug/live/var/run/…   projected token, readOnly
                                                                       /.plug/live/data        PVC, as the workload has it
```

- `mount-workload <name> <agent-port> <password> [<path>,…]`
  (`agent/mountworkload.go`): ONE clone of the workload for the session
  (`workloadreader.go`: its image pinned by digest, its env and envFrom, its
  API-backed volumes, its service account with automount off, its identity,
  on its node, plug-agent brought by an init container). Every file mount the
  clone carries is mounted a SECOND time under `/.plug/live/<cluster path>`,
  `readOnly: true`; every data volume (the claims of any container, what
  PVC-backed mounts) there too, as the workload mounts it. One mount-serve
  serves `/.plug/live` (`PLUG_SMB_ROOT`) as one share. Answers "# " notes
  (what is not served and why: a path the clone needs for itself, a
  ReadWriteOncePod claim), then `mounted host=… port=445 share=vol user=plug
  file=/etc/tls … volume=/data …`; `none` when there is nothing to serve (or no
  workload behind the name); `error: unsupported: …` from an agent with no
  orchestrator access. The
  paths listed last are left out (`--no-mount=/a,/b`), files and volumes.
- It is a mount helper like a volume's: named `mountHelperName(name,
  "_workload", port)`, labelled `plug.mount=1` with the session owner, a
  Service in front for the name. So `mount-status`, `unmount-volume` (volume
  token `_workload`), the dial (`mountDialAddr`), the re-provision after a
  reconnect and the sweep (`sweepMountHelpers`) treat it as any other: its
  lifetime is the session's, not the reader pod's 2 min TTL.
- It is also the plug pod env-of reads the workload through when
  its image has no `cat` (`k8sFindClone`): no reader pod beside it.
- Read-only by the kernel: a file mount is `readOnly`, so a write through SMB
  is refused by the clone's kernel (EROFS, "Read-only file system" on the
  client). A data volume is read-write. The kubelet's `..data` links are
  relative and inside the share, and smbserver's root is an `os.Root`, which
  follows a link that stays inside it; the nested mount points are plain
  directories to it.
- Downward files say the WORKLOAD's values: every plug pod's downwardAPI item
  (a downwardAPI volume, a projected one's source) is rewritten to read an
  annotation of the plug pod, `plug.downward/<n>`, that carries the value the
  workload's pod has (`downwardItems`). The kubelet writes it as it would the
  workload's own; the former override of the copied files is gone.
- Identity: the clone runs as the workload (its securityContext), so what a
  developer writes to a data volume is the workload's. Started as root, it
  becomes the owner of the first data volume (`PLUG_SMB_OWNER_OF`); a share of
  files alone stays as it started.
- Client (`cli/mountshare.go`): `startMounts` asks for the share first, for
  each workload whose volumes are mounted by default, and mounts it ONCE at
  `R = <session dir>/<name>` (a drive letter on Windows), so a cluster path P
  is R/P, the layout the copy and the per-volume mounts had. The volumes go
  into `autoMounts` (R/P), the files are recorded by the projection
  (`recordLiveFiles`: the arguments follow them, and `removeProjectedFiles`
  only forgets them, never deletes through a mount). One record
  (`markMounted`), so `plug mounts` ("name (files and volumes)"), the sweep of
  a dead session's mounts and `plug doctor` cover it. Teardown: unmount R,
  `unmount-volume <name> _workload <port>`, and the session directory is
  removed only once no mount point of the session is still mounted.
- Docker and Compose have the same share (`dockerMountWorkload`): ONE helper
  container for the session, with the container's secret files (the binds
  under /run/secrets) read-only and its data volumes as the container has
  them, each at its path under liveRoot. A host file edited in place is read
  next; one replaced by rename is not seen through a single-file bind.
- Swarm has it too (`swarmMountWorkload`): ONE helper service for the
  session that declares the service's own secrets and configs, each
  retargeted to its path under liveRoot (owner and mode as declared, mounted
  read-only by Swarm), and its data volumes, on the node of the service's
  last task. No reader service, no task of the workload needed: one with no
  shell is served the same. The agent dials it at its task's address
  (`tasks.<alias>`, a name the client never sees): through the service's own, the share would see the
  overlay's load balancer connect, which its filter refuses.
- Nothing to serve (`none`, or an agent with no orchestrator access):
  nothing is mounted, and nothing is copied. There is no other path for a
  workload's files and volumes than its share.
- A share that exists and cannot be had (a clone that cannot start, a share
  this machine cannot mount) ends the session before the takeover, with the
  reason, the clone released.
- Under `--dockerrun` the same share is asked for and nothing is mounted on
  the host: the container gets it as one cifs docker volume (above). A path
  the user's own `docker run` line mounts is left to the user.

Image-only variables. The clone (and Swarm's image merge, and Compose's
inspect) hand over the ENV the IMAGE declares; distroless's
`SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt` names a file that is not on
the developer's machine and breaks TLS in Python, curl and OpenSSL. So a
variable only the image sets, to an absolute path, outside what plug hands
over, is left out, with one note (`leaveOutImagePaths`, `agent/envof.go`).
Which ones are the image's: on Kubernetes what a second init container of
the workload's image, with none of the spec's variables, writes down
(`/.plug/image.env`, `plug-agent env-dump`), read in a clone when one runs,
else the spec's names (an envFrom without a prefix may bring any key, so then
nothing is); on Swarm the image read on the node against the spec's keys; on
Compose the image's Config.Env, a key whose value is still the image's. A
variable the spec sets stays, whatever it says.

## The pieces

Agent (`agent/mount.go`, `agent/mountserve.go`):
- `mount-workload` - the workload's share (above), on every backend.
- `mount-volume <name> <volume-or-path> <agent-port> <password>` - starts the
  helper, answers `mounted host=<name> port=445 share=vol user=plug`. The
  client is told 445; the helper listens on 1445, which needs no privilege:
  the agent dials 1445 itself (`mountDialAddr`). On Kubernetes it dials the
  helper POD's address, past the Service: a kube-proxy that masquerades
  Service traffic (a pod CIDR it does not take for the cluster's) shows the
  helper the node's address, which its filter refuses. The Service stays, as
  the name the cluster resolves and the client is given. The
  helper's name carries (workload, volume, session port): one per session,
  so two developers may mount one volume, and a re-provision is a new helper
  beside the old one.
- `unmount-volume <name> <volume-or-path> <agent-port>` - removes it.
- `mount-status <name> <volume-or-path> <agent-port>` - where the helper
  stands, in the orchestrator's own words ("pending: no suitable node
  (scheduling constraints not satisfied on 2 nodes)", "ImagePullBackOff",
  "exited, exit code 1"): what the client's progress line shows while it
  waits, and the error when the helper never answers.
- The helper carries `plug.mount=1`, `plug.mount.of`, `plug.mount.volume`,
  `plug.mount.owner` (the agent that created it; on Kubernetes also
  `plug.mount.helper`, the selector of its Service) and the session owner (`plug.session.owner`, a label on Docker/Swarm, an
  annotation on Kubernetes since a label cannot hold `host:port`).
  `sweepMountHelpers` runs with every sweep (boot gc and every minute) and
  removes a helper whose session no longer answers, and says so in the
  agent's log. A helper whose `plug.mount.owner` is another agent that still
  exists is left to that agent, as a signpost is: every agent on one Docker
  engine or Swarm sees every helper, and one failed dial from a neighbour
  removed a live session's mount (seen in the e2e, ten agents per engine).
- `mount-serve` (the helper's process): serves `/mnt/vol` in process, with
  everything from its environment (the credential, or its file when Swarm
  mounts it as a secret; the share; `PLUG_SMB_ALLOW`, the addresses the agent
  connects from), nothing on disk. It runs without privilege under the
  workload's uid and gid, which the agent reads on the workload's process
  (`helperIDs`), so what the developer writes is what the workload reads
  back, and a restricted admission (OpenShift's SCC, Pod Security) lets the
  pod in. Started as root, it becomes the owner of the volume's root instead
  (`serveIdentity`).
- RBAC (`deploy/plug-k8s.yaml`): `pods` create/delete, `persistentvolumeclaims`
  get (to refuse a ReadWriteOncePod claim with the reason), and the
  `services` create/delete already granted for the Service in front of the
  helper.

Client (`cli/mount.go`, `cli/mount_{darwin,linux,windows}.go`):
- `startMounts(cfg)` runs BEFORE `startExposes` at the three launch sites, so
  the environment projection sees the mounts, and before the child exists (on
  Linux it clones its mount namespace from this one). It dials its own
  transport, opens a liveness forward (`Expose` of a spec whose local port
  refuses: nothing connects, the agent's sweep only asks whether it answers),
  asks for each automatic name (`-s` names and `--env-of`) the workload's
  share (`mount-workload`), then for each explicit `--mount`: `mount-volume`, wait for the helper's port, start the local
  forward, mount, record. A reconnect during that wait moves the liveness
  port: the helper is asked for again under the new one before it is
  mounted, and `armRearm` re-provisions at once any mount left under an old
  port. `autoMounts` is what the projection reads
  (`autoMountsFor`, one cluster path → local path per mount) to repoint
  variables with `localizeVolumeEnv`.
- Each mount is a progress line on stderr (`cli/progress.go`): redrawn in
  place with a spinner, the step and the elapsed time on a terminal, plain
  lines otherwise; the helper's state is asked every 3 s while waiting.
- `OnRearm` of the liveness forward re-provisions every helper under the new
  port and retargets the forwards (and re-pins the new name on Windows).
- Windows and the multicluster router: the kernel's SMB client is nobody's
  child, so the ancestry walk would refuse its flow. A session PINS the
  helper's name to its cluster (`tun.PinName`, a `.pins` sidecar beside its
  registry marker), and the router (`multiDial`) attributes a pinned name
  before any walk; the dialFunc carries the destination name for it.
- Teardown: unmount, close the forward, `unmount-volume`, forget the record,
  remove the session directory once nothing is mounted under it.
- Records (`~/.plug/mounts/`, `key = value` files like served names): pid,
  path, spec, local address, cluster, and whether the mount was automatic. `sweepOrphanMounts` runs before any mount and
  unmounts what a dead session left; `plug doctor` reports it ("live
  mounts"), `--fix` unmounts.
- macOS: `mount_smbfs -N //user:pass@127.0.0.1:port/share path` as the user
  (applyPrivDrop). SMB multichannel is turned off for the loopback server
  through a scoped section plug adds once to the real user's
  `~/Library/Preferences/nsmb.conf` (`[127.0.0.1] mc_on=no`): after a
  reconnect, macOS looked for the NIC behind 127.0.0.1, found none
  (`smb2_mc_update_main_channel: could not find one of the nics`) and dropped
  the session it had just recovered. `umount`, then `diskutil unmount` as a
  fallback (diskarbitrationd has its own identity). After mounting, plug
  probes the mountpoint once and, on EPERM, names TCC (see below).
- Linux: `unix.Mount("//<host>/vol", path, "cifs", 0, "ip=…,port=…,user=…,pass=…,uid=…,gid=…,file_mode=0664,dir_mode=0775,noperm,nobrl")`,
  no `vers=` (the dialect is negotiated), lazy detach on a busy unmount.

The wire: `--mount` and `--no-mount` cross the launcher→core exec raw, like
`-s` and `--no-env`, and are stripped back by `stripLeadingAll`. A bare
`--no-mount` dials nothing for mounts; `--no-mount=/a,/b` is passed to
`mount-workload` as its last argument, and the variables and arguments at or
under those paths are put back to the pod's paths (`mountPolicy.leaves`).

## What was proven, and how to run it again

- `cli/mount_e2e_test.go`, against a real agent (`PLUG_MOUNT_E2E=host:port`,
  a cluster with a workload `geo` mounting a volume at `/data`;
  `PLUG_MOUNT_E2E_RW=1` to read and write through the mount where the shell
  may, `PLUG_MOUNT_E2E_ORPHAN=1` and `PLUG_MOUNT_E2E_AGENT_CONTAINER=<name>`
  for the two lifecycle tests):
  - mount, teardown, helper gone, record gone;
  - **kill -9** of a session holding a mount: the mount outlives the process,
    the next run's sweep unmounts it and forgets the record, the agent's
    sweep reaps the helper on its own within its minute;
  - **agent restart** under a held mount: the liveness forward re-arms, the
    helper is re-provisioned with the same credential, the mount is intact;
  - the automatic mounts: mounted under the session directory, named by
    `autoMountsFor`, unmounted and the directory removed at teardown;
    `--no-mount` mounts nothing.
- On Linux, in a privileged container against a local Compose cluster
  (Docker Desktop's kernel has cifs built in): the real binary,
  `plug -c --env-of vol-linux` with no flag - `$VOL_DIR` repointed, seed
  read, file written and served by the workload by name.
- The workload's share on a real cluster (kind, v1.36, a Linux container
  mounting the clone's port through `kubectl port-forward` with `mount -t
  cifs`, the options plug's Linux client uses; mounting SMB from the macOS
  shell under the editor answers EPERM, TCC): a workload with a Secret, a
  ConfigMap, a downwardAPI volume, a projected token (audience vault, 600 s)
  and a PVC, running as 1000:1000. Read at their cluster paths under the
  share; the downward files said the WORKLOAD's name and labels; a write to
  the Secret's mount refused ("Read-only file system"), a write to the PVC
  accepted, owned 1000:1000 and read back by the workload. `kubectl patch` of
  the Secret: the new value through the mounted share 47 s later, without
  remounting; a ConfigMap patch: in the clone and through the share in the
  same second (54 s, the kubelet's sync), so the SMB client adds no visible
  lag (smbserver breaks a level II oplock when the file moves under it). The
  token was renewed by the kubelet (at 80% of its TTL) and the new one read
  through the share, bound to the clone, which lives as long as the session.
  A distroless workload (static-debian12:nonroot): the clone started, its
  `image.env` named SSL_CERT_FILE, the spec's variable was not in it.
- In CI, the workload env cell on Kubernetes adds the live files: the
  session's process rotates its leg's key of the `live-files` Secret through
  chaos (`/rotate-secret`) and reads the new value through `$LIVE_DIR`,
  repointed at the share, within 150 s.
- In CI, the "Live mount" cell on the three families × three OSes: automatic
  (`-c --env-of vol-<os>`, `$VOL_DIR` repointed) and explicit (`--mount`),
  each reading the workload's seed through the mount and writing a file the
  workload then serves over http, fetched by name through plug; the path
  unmounted after. On Windows the automatic mount lands on a drive letter,
  the explicit one is `--mount vol-win:/data:Y:`, and `net use` must show
  no plug share once the session is over.

## Where to look when something is off

- `plug doctor`: "live mounts" says what a dead session left; `--fix`
  unmounts. The helper: `docker ps --filter label=plug.mount=1` /
  `docker service ls` / `kubectl get pods -l plug.mount=1`; its log is the
  helper's own, `plug-agent mount-serve` (`docker logs`, `kubectl logs`).
- "Operation not permitted" on every file of a mount that succeeded, on
  macOS: TCC. Since Catalina a process only touches a NETWORK VOLUME if the
  app it runs under has the permission (System Settings > Privacy & Security
  > Files and Folders > Network Volumes). Terminal asks once; a shell inside
  an editor may never have asked. plug says it after mounting. The server is
  not the problem: `smbclient` reads and writes through it.
- The mount dies a few seconds after a reconnect, on macOS: the nsmb.conf
  section is missing (`~/Library/Preferences/nsmb.conf`, `[127.0.0.1]`,
  `mc_on=no`); the kernel log says `smb2_mc_update_main_channel`.
- The mount times out while the helper answered: the helper refused the
  agent's source address. mount-status reads the last refusal from the
  helper (`plug-agent mount-refused`, by exec: the pod's log is gone with it,
  and `pods/log` is no rule the Role grants), and the client's error names
  the address and `PLUG_MOUNT_ALLOW=<address>` to let it in.
- The helper never answers: its log (it listens on 1445). A Swarm helper Pending: the
  volume is on another node than the one it was placed on (best-effort from
  the last task's node). A Kubernetes helper Pending: the claim is
  ReadWriteOncePod (refused with the reason when the RBAC lets plug read the
  claim), or the RBAC predates `pods` create.
- "no container answers to X": the workload is not reachable under that name
  from the agent's networks (the same rule as env-of).

## Watch list

Not defects in what ships; the points to weigh if the feature becomes a
sensitive one.

- Windows: an explicit `--mount` at a DIRECTORY needs the symlink privilege
  (Developer Mode or elevation); a drive letter needs nothing. The redirector's
  own reconnection after a tunnel blip is Windows' to do (not exercised).
- SQLite/GeoPackage files over SMB: range locks are weaker than local ones,
  and the Linux and `--dockerrun` mounts pass `nobrl`, so none are taken at
  all; flat files are fine. plug does not warn about it.
- Swarm on several nodes: the helper follows the node of the workload's last
  task (what Swarm itself would give the workload); a service that never ran
  has no node to follow. A helper that cannot be placed says so through
  mount-status ("no suitable node …") rather than timing out mute.
- Throughput and per-operation latency are those of SMB over an SSH tunnel:
  fine for a development session, not a data pipeline.
- The share's files are as fresh as the kubelet makes them (its sync period,
  about a minute), and a subPath mount is never updated, in the clone as in
  the workload. A process that keeps a file open keeps reading what it opened.
- A projected token read through the share is bound to the CLONE, not to the
  workload's pod: valid while the session lasts, renewed by the kubelet. A
  verifier that checks the pod name in the token's claims sees the clone's.
- Two workloads of one session whose share roots would collide (a workload
  named like the first component of another's fallback volume path) are not
  guarded against.
- The image-only rule cannot tell, on Kubernetes without a clone, a key an
  envFrom without a prefix brought from one the image set: nothing is left
  out then. With a clone, a key the spec's envFrom sets to the image's very
  value counts as the image's.
