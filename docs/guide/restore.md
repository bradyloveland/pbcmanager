# Restoring files

You can look inside any backup from the web UI, download files from it, or put files back on the client. Only the folders you open and the files you pick are read from PBS, so this works quickly even for a backup of many terabytes.

## Browse a backup

1. Open the backup job (**Backup jobs → *the job***).
2. Under **Snapshots on the server**, find the backup you want and click **Browse files**.
3. If the job backs up more than one folder, pick the folder at the top.
4. Click a folder's name to open it. The path above the list goes back up.

## Download

Every row has a **Download** button. A file downloads as it is. A folder downloads as a `.zip` file with everything in it.

The server fetches the file from PBS and passes it straight to your browser, without storing it. The client isn't involved, so this works even when the client is off.

## Restore to the client

1. Tick the files and folders to restore. A folder is restored with everything in it. You can tick items in several folders before you continue. To restore the whole folder the job backs up, use **Restore everything in …**.
2. Click **Restore…** and choose:
   - **Where to:**
     - **Where they came from** puts files back in their original place.
     - **Another folder** puts them in a folder you name, such as `/root/restored`. Files keep their folders inside it, so `/srv/media/Docs/a.txt` goes to `/root/restored/Docs/a.txt`. The folder is created if it doesn't exist.
   - **If a file already exists:**
     - **Keep the existing file** restores only files that are missing.
     - **Replace it with the backup's copy** overwrites the existing file, so changes made since the backup are lost.
3. Click **Start restore**. The restore page shows how it's going, and what happened when it's done: how many files were restored and how many were kept.

The client does the restore with `proxmox-backup-client`, using the job's own settings. It keeps going if the server restarts, or if you close the page. Each job's page lists its recent restores under **Restores**.

The client first unpacks files into a hidden folder named `.pbcm-restore-…`, next to where they go. When everything has arrived, it moves them into place. As a result:
- A failed or cancelled restore changes nothing.
- The folder being restored to needs enough free space for the files being restored.
- Backups skip these folders, so a backup that runs during a restore doesn't pick up a half-finished one.

### Only the client's own backups

A client restores only backups it made itself. It knows them from its own run history (kept for 90 days by default) and from a list it keeps of every backup since version 2.6.0. Backups older than that, for example ones made by PBS Backup Manager 1.x, are refused. You can still browse and download their files, or restore them with the PBS web interface or `proxmox-backup-client`.

This is a safety measure. The server's API token can upload backups as well as read them. Without this check, someone who took over the server could upload a backup of their own and "restore" it over the client's system files. PBS doesn't let an existing backup be replaced, so a backup the client wrote itself can be trusted.

A file is never replaced by a folder, or a folder by a file. If the type has changed since the backup, the existing one is kept and the log says so.

## Encrypted backups

If the job uses an encryption key file, only the client can read the backups. You can't browse or download them from the web UI. You can still restore a whole folder to the client with **Restore everything in …**.

## Permissions

The server browses and downloads with the destination's API token. That works with the **DatastoreBackup** role as long as the token owns the backup, which it does if it made the backup. Backups made with another token, for example by PBS Backup Manager 1.x, need the read-only **DatastoreReader** role as well. Otherwise browsing says the token isn't allowed to read the backup.

## Without the web UI

The PBS web interface can also do this: **Datastore → Content**, open the snapshot, select the `.pxar.didx` or `.mpxar.didx` file and click **File Restore**. On the client, `proxmox-backup-client restore` and `proxmox-backup-client catalog shell` work too.
