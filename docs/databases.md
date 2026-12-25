# Databases

Open **Databases** in the dashboard, or use `porto database`, to run PostgreSQL in
a Porto-managed Kubernetes cluster and to browse or create SQLite databases.
Both engines are optional and work on the local machine only; they are not
exposed through remote environments.

## PostgreSQL

PostgreSQL runs through the [CloudNativePG](https://cloudnative-pg.io) operator.
Enable Kubernetes and create or start a [cluster](runtimes.md) first, then:

```sh
porto database postgres install-operator --context <name>
porto database postgres list --context <name>
porto database postgres create orders --context <name> --instances 1 --storage 5 --version 18
porto database postgres connection orders --context <name> --reveal
porto database postgres stop orders --context <name>
porto database postgres start orders --context <name>
porto database postgres delete orders --context <name> --confirm
porto database postgres restore orders --context <name>
```

`create` also accepts `--namespace` (default `default`, created when missing),
`--storage-class`, `--database` (default `app`) and `--owner`. Without
`--version` the operator picks the PostgreSQL release.

### The operator

Installation is explicit. Porto downloads the CloudNativePG 1.31.0 manifest,
checks it against a pinned SHA-256 digest, applies it and waits for the operator.
Progress and failures appear on the page and in **Activity**; a failed
installation can be retried.

If CloudNativePG is already in the cluster, Porto uses it as it is. It never
updates, relabels or removes an operator it did not install, and never downgrades
its own.

### Connections

Each cluster has a read-write Service (`<name>-rw`) and a read-only one
(`<name>-ro`). The password stays in the cluster's Secret and is returned only
after **Show password**, **Copy URL** or `--reveal`. **Forward to localhost** opens
a normal Porto [port forward](runtimes.md), which you stop from **Port forwarding**.

### Stop, delete and backups

Stopping uses CloudNativePG hibernation: pods go away, volumes stay.

**Deleting keeps the data by default.** The cluster goes away and its volumes
appear under **Kept data**, using disk space until you act on them:

- **Restore** recreates the cluster in the same namespace with the same name,
  settings and PostgreSQL image. The password is new, so update your apps.
- **Erase data** permanently removes the volumes. In the CLI:
  `porto database postgres erase <name> --context <name> --confirm`.

To remove a cluster and its data in one step, use **Delete with data** or add
`--erase-data` to `delete`. A cluster that never finished starting has no data to
keep and can only be deleted this way.

Kept data belongs to its name: a new cluster cannot reuse that name until you
restore or erase it, and another name cannot claim it. Deleting the namespace or
the whole Kubernetes cluster still removes the volumes.

**Porto does not configure backups or point-in-time recovery.** Kept volumes are
not a backup, and extra instances protect only against a pod failure, not against
the loss of a local cluster. Configure [CloudNativePG backups](https://cloudnative-pg.io/docs/) before
storing data you cannot recreate.

Clusters created by other tools are listed read-only. Porto shows their state and
connection details but does not stop, start or delete them.

## SQLite

SQLite support comes from [sql-not-so-lite](https://github.com/synctune-open/sql-not-so-lite).
Enable it in **Settings**, then:

```sh
porto database sqlite list
porto database sqlite create notes
porto database sqlite schema managed:notes
porto database sqlite delete notes --confirm
```

The list combines databases created through sql-not-so-lite with SQLite files
found in your projects. `schema` takes the `id` printed by `list`. Project files
are read-only here: Porto never deletes them.

See [sql-not-so-lite](integrations.md#sql-not-so-lite) for how Porto finds an
existing daemon or binary, and what it runs when there is none.

## Local API

| Method and path | Purpose |
| --- | --- |
| `GET /api/databases/postgres?context=` | Operator state, clusters and kept data |
| `POST /api/databases/postgres/operator` | `{context}`; starts the installation and returns an operation |
| `POST /api/databases/postgres/clusters` | `{context, namespace, name, instances, storageGiB, storageClass, database, owner, version}` |
| `GET /api/databases/postgres/clusters/{namespace}/{name}/connection?context=` | Connection details; add `reveal=true` for the password |
| `POST /api/databases/postgres/clusters/{namespace}/{name}/stop` or `/start` | Hibernate or resume, with `?context=` |
| `DELETE /api/databases/postgres/clusters/{namespace}/{name}?context=&confirm=<name>` | Delete the cluster and keep its volumes; add `eraseData=true` to remove them |
| `POST /api/databases/postgres/retained/{namespace}/{name}/restore?context=` | Recreate a deleted cluster on its kept volumes |
| `DELETE /api/databases/postgres/retained/{namespace}/{name}?context=&confirm=<name>` | Erase kept volumes |
| `GET` or `POST /api/databases/sqlite` | List databases, or create one from `{name}` |
| `GET /api/databases/sqlite/schema?id=` | Tables, columns and row counts |
| `DELETE /api/databases/sqlite/{name}?confirm=<name>` | Delete a database created through sql-not-so-lite |
