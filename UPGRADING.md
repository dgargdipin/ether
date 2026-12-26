# Upgrading Ether

Install the new version over the old one, the same way you installed Ether, and keep the same data folder. Your Plex identity, viewers, watch history, collections, profiles and source settings are stored there and carry over from any 0.2, 0.3 or 0.4 version.

What changed in each version is in the [release notes](https://github.com/braedonsaunders/ether/releases). Read the "Upgrading" part of the version you are installing.

## Before you start

- **Back up first.** You need the database, the configuration and the credential key from the same moment. For SQLite, download a snapshot under **Maintenance › Backups**. For PostgreSQL, make your own database dump as well.
- **Check your free space.** For a SQLite database, keep about twice its size free, or about three and a half times when you come from 0.4.1 or older. If there isn't enough room, Ether updates without making its own safety copy.
- **You can't go back without that backup.** Never run an older Ether on a database that a newer version has already opened. See [Going back](#going-back-to-an-older-version).

## Install the new version

- **In the app:** open **Maintenance › Updates** and install the version it offers. The **Channel** setting there chooses between stable releases and betas. Docker, Linux packages and the Mac app can't replace themselves, so use the steps below for those.
- **Windows:** run the new `EtherSetup` installer. Don't uninstall the old version first. The installer stops Ether, updates it and starts it again, and `%ProgramData%\Ether` stays as it is.
- **macOS:** quit Ether, replace it in **Applications** with the copy from the new DMG, and open it.
- **Debian, Ubuntu, Fedora, RHEL:** install the new `.deb` or `.rpm` with your package manager. Data stays in `/var/lib/ether`.
- **Docker:** pull the new image and recreate the container with the same volumes.
- **Kubernetes:** see [Ether on Kubernetes](docs/kubernetes.md).

## What happens on the first start

Ether makes the quick database changes, starts serving, and finishes the rest in the background. In our tests that took 9 to 30 minutes for databases of 2 to 12 GB. Very large libraries and slow drives take longer. You can keep watching while it runs, and **Overview** shows how far it is.

If the data folder is a folder of your computer shared with Docker Desktop, the whole update runs before Ether answers. Leave the container running until it does.

Please let it finish. If you do have to stop Ether, stop it normally and give it time to close; it carries on where it was at the next start.

If Ether can't start, open `/ether/` in a browser. The recovery page shows what went wrong and can restore a SQLite snapshot.

## Clusters

Back up the shared database and every node's configuration and credential key. **Maintenance › Updates** handles updates between recent versions.

From 0.2, stop all nodes first and make sure no old node can write to the database, upgrade them together, and check that every node runs the new version before you let viewers back in. Follow the [cluster upgrade runbook](docs/acceptance/upgrade.md).

## Going back to an older version

1. Stop every Ether process that uses the database.
2. Restore the database, the configuration and the credential key from the backup you made before the upgrade.
3. Install the older version and start it.

For SQLite, you can restore a snapshot under **Maintenance › Backups**, but install the older version before the newer one opens the restored database again. For PostgreSQL, restore your dump while all nodes are stopped.
