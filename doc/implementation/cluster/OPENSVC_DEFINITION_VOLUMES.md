# Volumes of a pushed service definition follow it (OpenSVC v3)

## The problem

On OpenSVC v3 a `volume#N` of a service is an object of its own, `<namespace>/vol/<name>`,
made once (at the provision or the first start) with the size the definition declared then.
Pushing the definition again (`update-opensvc-template`, `update-opensvc-config`, the rolling
restart's push) rewrites the service object only. The volume object keeps its old size.

Seen on a test server: a ColumnStore server's `/dev/shm` volume (`{name}-shm`, the shm pool)
had been made at 512 MB. Its definition now declares 2 GB, because a workernode died on 512 MB
("DBRM is in READ-ONLY mode"). After the push and a restart, the volume object still had
`size = 512mi`. cpimport's preflight needs 1 GB of /dev/shm, so every CDC load fell back to
LOAD DATA without saying so. Every server upgraded from an older release is in that state.

## What a push does now

`openSVCGrowDefinitionVolumes` (`cluster/prov_opensvc_volume_push.go`) runs after both pushes
(`OpenSVCUpdateDatabaseTemplate` and `OpenSVCUpdateAppTemplate`), once the node has loaded the
definition. For each `volume#N` that declares a size of its own (a literal: `{name}-shm`,
`{name}-sec`, an app volume with a size), it reads the volume object's `DEFAULT.size` and:

- the same size: nothing to do;
- larger than declared: logged, left as it is. A volume is never shrunk live: it holds data, or
  memory that is in use;
- smaller: grown through the om3 resize action (`POST .../vol/<name>/action/resize`,
  `openSVCResizeVolumeTo`, which is the database disk path's `openSVCResizeVolume` for any size),
  followed through the instance monitors (`WaitVolumeResizeV3`);
- not found: a volume the definition gained. A start does not make a volume object: om3 makes
  one only at a provision with the leader flag. A server given ColumnStore by a tag (its
  definition gains `{name}-shm`, its `/dev/shm`) stayed down after its restart with
  "volume ... does not exist" (a dev child, 09/12). So when the service's instance on the
  server's node is provisioned (`true`, or `mixed`: all but what the definition just gained), the
  push provisions that resource there with the leader flag (`ProvisionInstanceResourceV3`:
  `om <svc> instance provision --rid volume#N --leader`), which makes the volume object from its
  pool at the declared size. It then waits, up to 2 minutes, until the object exists, before the
  restart that takes the definition. A service not provisioned yet is left to its own provision.
  A refused or unfinished provision is WARN0384 ("not made: ..."), never a reprovision of the
  service.

A volume whose size is `{env.size}` (the data volume, an app volume with no size of its own)
follows the disk. It keeps its own path (`prov-db-disk-size`, `prov-app-disk-size`), gated by
the dynamic resource switches. The push does not resize it.

## tmpfs volumes (the shm pool)

The om3 resize action handles a tmpfs volume (checked on om3 rc56 and on a dev cluster): it
writes `DEFAULT.size` and remounts the tmpfs with the new size (`mount -o remount,size=`). The
containers that bind-mount it see the new size at once, without a restart. A shrink is answered
`400 ... a resize only grows`.

Two cases needed more than the action:

- **Older layout.** A volume made by an older om3 has its size in `fs#N.mnt_opt = size=512m`
  and no `size` keyword. The live grow works, but the next mount takes `mnt_opt` again, so a
  restart undid it (checked on a dev cluster). Before growing, repman sets the volume's tmpfs
  sections to `size = {DEFAULT.size}`, the layout om3 makes now, and removes `size=` from
  `mnt_opt`. Left in, om3 reports it ignored, which is a warn on the volume, and a failover
  service in warn refuses every orchestration. The other mount options are kept. A volume that
  needs no grow is not touched.
- **Volume down** (its service stopped). There is nothing to remount. om3 records the size and
  reports `resize failed`. repman reads the size back: if it is recorded, the next start mounts
  it, and that is not a refusal.

## A refusal

A grow the orchestrator refuses (or that does not settle) is **WARN0384**, a warning in the
config domain (`ConfigStateMachine`), listing each volume, its owner, the size asked and the
reason. It is never a reprovision, because the volume is data. The next push asks again; a push
that finds the volume at its size clears it. A refusal whose server or app is gone is dropped.
The push itself does not fail.

## Scope

Only OpenSVC v3 has volume objects. On v2 and on the collector API, the definition push is
unchanged. Kubernetes and the other orchestrators do not push an om3 definition.

## Tests

- Unit (`prov_opensvc_volume_push_test.go`): the volumes a definition sizes, including the shm
  volume a ColumnStore server renders, with their resource ids; a missing volume made only on a
  provisioned instance (`TestInstanceProvisionedOn`), asked once and waited for, bounded
  (`TestMakeVolumeObject`); how a volume object's size and kind are read; the move
  of the older tmpfs layout; WARN0384 opened, cleared, and dropped when its server is gone.
- Dev cluster: a server whose shm-pool volume is smaller than its definition, then
  `update-opensvc-template` and a restart through repman's API; `df` in the container shows the
  declared size.
