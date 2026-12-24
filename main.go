// Tessera CLI — command-line interface for Tessera decentralized storage.
//
// Commands:
//
//	tessera login       Connect this machine to Tessera
//	tessera signup      Create an agent account (API key shown once)
//	tessera account     Show billing account, balance, and usage
//	tessera topup       Add funds (crypto address, invoice, or card)
//	tessera logout      Remove local credentials
//	tessera whoami      Show current account identity
//	tessera status      Account info + total storage used
//	tessera list        List all files (path, size, date)
//	tessera upload      Upload a file or folder
//	tessera download    Download a file
//	tessera delete      Delete a file
//	tessera share       Share a file with a link / list or revoke share links
//	tessera fetch       Download a file from a share link
//	tessera mv          Rename or move a stored file or folder
//	tessera optimize    Repack under-filled 40 MiB blocks
//	tessera find        Search your files
//	tessera versions    List or restore retained versions
//	tessera trash       Soft delete, restore, empty
//	tessera audit       Verify durability
//	tessera usage       Storage usage and cost forecast
//	tessera index       Rebuild the local index
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// statusCommand is the `status` dispatch seam (precedent: serviceCommand):
// main passes the command arguments through it so `status --json` reaches
// cmdStatus's JSON branch. Tests replace it to observe the arguments without
// cmdStatus's network calls.
var statusCommand = cmdStatus

// version is the build version. The release workflow injects it from the git
// tag (v1.17.0 is the release this tree is for; the tag is cut after a live
// server test, not by this change):
//
//	go build -ldflags "-X main.version=${GITHUB_REF_NAME}" .
//
// It stays "dev" for local and non-tag builds, so a tag and `tessera version`
// cannot drift.
var version = "dev"

// cmdVersion prints this build's version. The value is injected at release
// time from the git tag (see the `version` var), so it always matches the tag.
// It also reports a newer release when one is known (best-effort, throttled).
func cmdVersion() {
	fmt.Println("tessera " + version)
	if cfg, err := loadConfig(); err == nil {
		if msg := updateNotice(cfg); msg != "" {
			fmt.Println(msg)
		}
	}
}

func main() {
	if len(os.Args) < 2 {
		notices := startBackgroundNotices("help", nil)
		printUsage()
		notices.print()
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	// Update check: the notice is printed after every command (success,
	// failure, usage error or --help) whenever a newer release is known; a
	// stale cache is refreshed in the background so it never delays the
	// command.
	notices := startBackgroundNotices(cmd, args)
	switch cmd {
	case "upload", "put", "download", "get", "optimize":
		configureProgress(args)
	}

	// Retired-for-now commands answer before any --help handling, so
	// "tessera sync --help" gets the same clear message and a non-zero exit.
	if notAvailableYetCommands[cmd] {
		notAvailableYet(cmd)
	}

	// "account delete --help" has its own text; only bare "account --help" here.
	if (hasFlag(args, "--help") || hasFlag(args, "-h")) && !(cmd == "account" && len(positional(args)) > 0) && printCommandHelp(cmd) {
		notices.print()
		return
	}

	switch cmd {
	case "version", "--version":
		cmdVersion()
	case "login":
		cmdLogin(args)
	case "signup":
		cmdSignup(args)
	case "account":
		cmdAccount(args)
	case "dashboard":
		cmdDashboard(args)
	case "secrets":
		cmdSecrets(args)
	case "topup":
		if !hasFlag(args, "--coins") && !hasFlag(args, "--minimums") && !hasFlag(args, "--help") && !hasFlag(args, "-h") && len(positional(args)) < 1 {
			usageError("topup <amount> [--asset <code>] [--invoice | --card | --x402] [--json] [--wait|--no-wait]  (tessera topup --help)")
		}
		cmdTopup(args)
	case "wallet":
		fatal("unknown command %q: local wallet commands were removed; add funds with 'tessera topup <amount>' (see tessera topup --help)", "wallet")
	case "promo":
		if len(positional(args)) < 1 {
			usageError("promo <code>")
		}
		cmdPromo(args)
	case "logout":
		cmdLogout(args...)
	case "update", "upgrade":
		cmdUpdate(args)
	case "whoami":
		cmdWhoami(args)
	case "status":
		statusCommand(args...)
	case "list", "ls":
		cmdList(args)
	case "upload", "put":
		if len(positional(args)) < 1 {
			usageError("upload <path> [--as <remote-path>]")
		}
		cmdUploadPath(positional(args)[0], args)
	case "download", "get":
		if len(positional(args)) < 1 {
			usageError("download <path> [--out <file>] [--offset <bytes>] [--length <bytes>]")
		}
		cmdDownload(args)
	case "delete", "rm":
		if len(positional(args)) < 1 {
			usageError("delete <path> [--purge] [--yes]")
		}
		cmdDelete(args)
	case "share":
		cmdShare(args)
	case "fetch":
		pos := positional(args)
		if len(pos) < 1 {
			usageError("fetch <shared-url> [out]")
		}
		outName := ""
		if len(pos) > 1 {
			outName = pos[1]
		}
		cmdFetch(pos[0], outName)
	case "mv", "move", "rename":
		if len(positional(args)) < 2 {
			usageError("mv <src> <dst> [--force] [--json]")
		}
		cmdMv(args)
	case "optimize":
		cmdOptimize(args)
	case "find", "search":
		cmdFind(args)
	case "versions":
		cmdVersions(args)
	case "trash":
		cmdTrash(args)
	case "audit":
		cmdAudit(args)
	case "usage", "du":
		cmdUsage(args)
	case "rates", "prices", "pricing":
		if err := runRates(args); err != nil {
			fatal("%v", err)
		}
	case "index":
		cmdIndex(args)
	case "config":
		cmdConfig(args)
	case "sync":
		cmdSync(args)
	case "mount":
		cmdMount(args)
	case "unmount", "umount":
		cmdUnmount(args)
	case "folder":
		cmdFolder(args)
	case "service":
		cmdService(args)
	case "uninstall":
		cmdUninstall(args)
	case "phrase":
		cmdPhrase(args)
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "ERROR: unknown command %q. Run '%s help' to see all commands.\n", cmd, filepath.Base(os.Args[0]))
		exitWithNotices(1)
	}

	notices.print()
}

// commandHelp is the --help text for file commands that have no flag parser
// of their own. Printed to stdout with exit status 0.
var commandHelp = map[string]string{
	"upload": `Usage: {exe} upload <path> [--as <remote-path>] [--quiet] [--json]

Upload a file or a folder (folders are uploaded recursively).

  --as <remote-path>  Store it under this remote path. For a folder it is the
                      remote folder the files go into. Without --as a file is
                      stored under its own name, and a folder under
                      tessera/<folder name>/ (upload photos stores
                      photos/a.jpg as tessera/photos/a.jpg)
  --quiet             Hide live progress (or set TESSERA_QUIET=1)
  --json              Print the result as JSON: uploaded files (path, size,
                      sha256, object_id), failed files, totals. Progress and
                      notes go to stderr

Uploading to a path that already holds a file replaces it as the current
file; the previous copy is kept as an earlier version ('tessera versions
<path>'), and it stays stored and counts toward storage until it is removed
with 'tessera delete <path> --purge' (or, if its bytes are identical to the
current file, by 'tessera optimize').

Retrying an upload that already went through stores the file again (an
earlier version with the same content); there is no idempotency key. To check
before retrying, run 'tessera list --json' and match path plus sha256.

During technical validation one upload of up to 40 MiB (one slab) is allowed.
A larger file is refused before anything is uploaded. With a balance, files of
any size can be uploaded.

`,
	"download": `Usage: {exe} download <path> [--out <file>] [--offset <bytes>] [--length <bytes>] [--quiet]

Download a stored file and verify its SHA-256.

  --out <file>        Local file name (default: the remote file's base name;
                      for a range: <name>.bytes-<first>-<last>)
  --offset <bytes>    Start reading at this byte (0 = first byte)
  --length <bytes>    Read this many bytes (default: to the end of the file)
  --quiet             Hide live progress (or set TESSERA_QUIET=1)

With --offset and/or --length the download is limited to that byte range and
only the slabs covering it are fetched (a seek inside a large video does not
download the whole file). The range is clamped to the file size; an offset at
or past the end is an error. A range read prints the range's SHA-256; the
whole-file SHA-256 is checked only on a full download.

Interrupted downloads restart from the beginning. To resume by hand, use
--offset with the number of bytes already on disk and append the result.
`,
	"delete": `Usage: {exe} delete <path>|<folder>/ [--purge] [--yes]

Move a file to the trash (restore with 'tessera trash restore'). A name
ending in / (or a remote folder with no file of that exact name) moves every
file under that folder to the trash.

  --purge     Delete permanently, with the file's earlier versions, instead of
              trashing. Cannot be undone
  --yes, -y   Do not ask for confirmation

Without a terminal (a script or an agent) --yes is required; without it
nothing is changed and the exit status is 1.

When an earlier version of the file is kept (see 'tessera versions'), moving
the file to the trash makes the newest earlier version the current file.
`,
	"share": `Usage: {exe} share <path> [--ttl 24h] [--single-use] [--json]
       {exe} share --list [--json]
       {exe} share --revoke <id> [--json]

Share one stored file with a signed link; whoever has the link can download
the file with 'tessera fetch <link>' until the link expires or is revoked.

  --ttl <duration>    How long the link works (default 24h; longest 720h/30d).
                      Examples: 30m, 4h, 24h, 168h
  --single-use        The link stops working after the first completed read by
                      'tessera fetch' (the indexer consumes it atomically)
  --list              List your share links (id, state, expiry, object)
  --revoke <id>       Revoke one of your links immediately; it stops working at
                      once. Revoking twice is harmless
  --json              Machine-readable output: id, url, path, object_key,
                      sha256, size, single_use, expires_at, created_at
                      (--list: link views; --revoke: the revoked link)

The link is a signed read-only URL for the file plus a server-side link id
(?sl=<id>): the link is bound to this account and this object, and
expiry/revocation/single use are enforced by the indexer. The URL still
returns the file's slab metadata JSON (the decryption key rides in the URL
fragment, which never reaches the server), so a plain 'curl' gets metadata,
not bytes — download with 'tessera fetch'.

Share links default to multi-use: they keep working until they expire unless
--single-use is given. A revoked or expired link answers 410 Gone with the
reason. Listing shows every link of this account, newest first.
`,
	"fetch": `Usage: {exe} fetch <shared-url> [out]

Download a file from a share link and verify its SHA-256.

  out   Local file name (default: download-<first 12 characters of the object
        id>)

The share link carries the file's encryption key in its fragment (the part
after #), so keep the whole link intact. A one-time link works only once: the
first completed read consumes it, and later fetches fail with 'share link has
already been used'. A cancelled or failed read does not consume it. A revoked
link fails with 'share link has been revoked'; an expired one with 'share link
has expired'.

'tessera fetch' needs a logged-in account (it reads the host list with this
account's key); the file itself is fetched from the hosts, not from the
sharer's account.
`,
	"mv": `Usage: {exe} mv <src> <dst> [--force] [--json]

Rename or move a stored file or folder without transferring its data.

  {exe} mv tessera/test/textfile.txt textfile.txt
  {exe} mv textfile.txt tessera/test/
  {exe} mv photos/ archive/

A destination ending in / or an existing remote folder keeps the file name.
A source that names a remote folder (prefix) moves every file under it.

The object id, size, SHA-256 and modification time stay the same. It moves
only the current copy. If the file has an earlier version, the newest earlier
version becomes the current file at the old path; otherwise the old path is
empty.

  --force   Replace an existing destination (it is moved to the trash)
  --json    Print a machine-readable result
`,
	"optimize": `Usage: {exe} optimize [prefix] [--dry-run] [--yes] [--json]

Repack files that sit in under-filled 40 MiB blocks into as few blocks as
possible. Separate uploads each start a new block, so ten 1 MB files
uploaded on different days occupy 10 blocks (400 MiB stored) instead of 1.

Shows a plan first: the files involved, blocks and stored size now and
after, savings, the one-off cost (download of the real data plus upload of
the new blocks, from live prices), monthly storage savings, estimated
payback, and estimated time to run. Then asks "Proceed? [y/N]".

Downloads only each file's real data, uploads them together with the same
paths, dates and hashes, verifies the new copies, and only then unpins the
old ones, so a failure never loses data. Paths and folders look as they did
before. Before repacking it removes earlier versions that are byte-identical
(same SHA-256) to the current file at the same path, such as those left by
re-uploading the same file; earlier versions with different content are kept. An optional prefix limits the plan to that remote folder (files
that share a block with it are included so the shared block can be freed).

  --dry-run   Show the plan only
  --yes, -y   Run without asking
  --json      Machine-readable plan; apply only with --yes
`,
	"account": `Usage: {exe} account [--json]
       {exe} account delete [--yes] [--json]   (see 'account delete --help')
       {exe} account purge-data [--yes] [--json]   (see 'account purge-data --help')

Show the account ID, balance, readiness and usage.
`,
	"list": `Usage: {exe} list [prefix] [--json]

List stored files (path, size, date), optionally under a remote prefix.
`,
	"status": `Usage: {exe} status [--json]

Account readiness and total storage used.
`,
	"whoami": `Usage: {exe} whoami [--json]

Show this machine's indexer, App ID, the public key of its app key (the
private app key stays in ~/.tessera/config.json as "app_key" and is never
printed), and whether an encrypted copy of the recovery phrase is saved here
(only if you chose one, with a phrase password, at an interactive
'tessera login'; see 'tessera phrase show').

whoami reads the local config only and does not contact the network, so it
succeeds (exit 0) even when the app key is missing or no longer valid. Use
'tessera status' to check the key with the indexer. --json adds
"local_check_only": true to say so.
`,
	"rates": `Usage: {exe} rates [--json]

Show the live price card from the billing system (no login needed): storage
per TB-month, uploads and downloads per TB, per GB and per 40 MiB block, and
what one block costs end to end. TB = 10^12 bytes. --json prints the raw
GET /api/v1/billing/rates document.
`,
	"usage": `Usage: {exe} usage [--by-folder] [--cost] [--json]

Storage used. --by-folder splits it per top-level folder; --cost adds the
netted egress estimate.
`,
	"versions": `Usage: {exe} versions <path> [--restore <n>] [--json]

List the earlier versions of a file, or restore one.

Uploading to a path that already holds a file keeps the previous copy as an
earlier version. Earlier versions stay stored and count toward storage until
removed with 'tessera delete <path> --purge' (the file and all its versions).

  --restore <n>  Make version n (from the list) the current file again; the
                 copy that was current is kept as an earlier version
  --json         The earlier versions as a JSON array ([] when there are none)
`,
	"audit": `Usage: {exe} audit [path] [--verify] [--limit <n>] [--json]

Check stored objects for redundancy; --verify also downloads each object
(without saving it) and checks its SHA-256 against the hash stored at upload.
`,
	"find": `Usage: {exe} find <pattern> [--content] [--json]

Search file names; --content searches inside text files.
`,
	"index": `Usage: {exe} index [--rebuild] [--json]

Show this machine's local file index (a cache of your file list), or rebuild
it from the network with --rebuild. Commands that change files rebuild it on
their own; this is only needed if it looks out of date.
`,
	"mount": `Usage: {exe} mount [remote-prefix] <mountpoint> [options]
       {exe} mount --status
       {exe} unmount <mountpoint>

Mount Tessera files as a local folder or drive. Files are read on demand
and writes are uploaded when an application closes the file.

  --read-only           Do not allow writes
  --cache-size <size>   Local read cache (default 512MB)
  --poll-interval <d>   How often to look for remote changes (default 5s)
  --protocol <p>        auto, nfs, fuse, or webdav
  --daemon              Run in the background
  --allow-other         Let other users access a FUSE mount
  --webdav-addr <addr>  Serve WebDAV on this address (Windows / headless)
  --persist-cache       Keep the read cache after unmount
  --drain-timeout <d>   How long unmount waits for uploads that are still progressing (default 5m)
  --status              List active mounts

Linux uses FUSE when /dev/fuse is available, otherwise a local NFS server.
macOS uses the built-in NFS client. Windows maps a drive with WebDAV.
`,
	"unmount": `Usage: {exe} unmount <mountpoint> [--force] [--drain-timeout <d>]

Unmount a Tessera drive started with 'tessera mount'. Pending staged uploads
are drained first. If files remain unsynced, unmount reports them and exits
non-zero. --force stops waiting, still detaches the kernel mount, and reports
any leftover staging files.
`,
	"config": `Usage: {exe} config [--json]
       {exe} config --trash-retention <days>   (negative turns the trash off; 0 or more keeps it on)
       {exe} config --update-check on|off
       {exe} config --host-hints on|off
       {exe} config --billing-url <url>

Show or change this machine's settings (~/.tessera/config.json).

Trashed files are not removed automatically: they stay in the trash, and
count toward storage, until 'tessera trash rm <path>' or 'tessera trash empty'.
A positive --trash-retention is accepted for compatibility but does not make
the trash expire. The trash list is kept on this machine
(~/.tessera/trash.json); files trashed from another machine are not listed here.

--host-hints on|off: uploads and downloads use the host hints the Tessera
indexer publishes (on by default). Hosts that failed recently are still
avoided first; hosts without a hint are chosen by measured throughput. Off uses
the SDK's stock host choice. TESSERA_HOST_HINTS=on|off overrides the saved
setting for one command.

--version-retention sets how many previous copies folder sync keeps
(default 1; 0 restores the default; a negative value is stored as 0 by
the flag parser). --default-jobs sets parallel transfers for folder sync
(1 to 64).
`,
	"trash": `Usage: {exe} trash list|restore <path>|rm <path>|empty [--yes]

Inspect, restore or permanently remove trashed files. Trashed files stay (and
count toward storage) until 'trash rm' or 'trash empty'; nothing expires
automatically. The list is kept on this machine (~/.tessera/trash.json), so
'trash list' shows only files trashed from here.
`,
}

func init() {
	commandHelp["put"] = commandHelp["upload"]
	commandHelp["get"] = commandHelp["download"]
	commandHelp["rm"] = commandHelp["delete"]
	commandHelp["ls"] = commandHelp["list"]
	commandHelp["du"] = commandHelp["usage"]
	commandHelp["search"] = commandHelp["find"]
	commandHelp["move"] = commandHelp["mv"]
	commandHelp["rename"] = commandHelp["mv"]
}

// printCommandHelp prints cmd's help when it has an entry in commandHelp.
func printCommandHelp(cmd string) bool {
	h, ok := commandHelp[cmd]
	if !ok {
		return false
	}
	fmt.Print(strings.ReplaceAll(h, "{exe}", filepath.Base(os.Args[0])))
	return true
}

// usageError prints a one-line usage hint and exits.
func usageError(usage string) {
	fmt.Fprintf(os.Stderr, "Usage: %s %s\n", filepath.Base(os.Args[0]), usage)
	exitWithNotices(1)
}

func printUsage() {
	exe := filepath.Base(os.Args[0])
	fmt.Print(strings.ReplaceAll(usageText, "{exe}", exe))
}

const usageText = `Tessera CLI — decentralized storage on Sia.

Get started:
  {exe} signup                  Create an account AND log this machine in
                             (shows your recovery phrase + API key once: keep both;
                             when output is not a terminal they go to a private
                             0600 file instead, see 'tessera signup --help')
  {exe} login --code <ABCD-1234>   Connect this machine with a code from /account
  {exe} login "<12 words>"      Restore your account on any machine (same account + App ID)
  {exe} login --api-key <key> ["<12 words>"]
                             Log in with your API key
  {exe} logout [--yes]          Remove local credentials (account and files stay)

Files:
  {exe} whoami [--json]         Show current account identity
  {exe} status                  Account readiness + total storage used
  {exe} list [prefix]           List files (path, size, date)
  {exe} upload <path> [--as <remote-path>] [--quiet] [--json]
                             Upload a file or folder (--as: name it remotely)
  {exe} download <path> [--out <file>] [--offset <bytes>] [--length <bytes>] [--quiet]
                             Download a file (--out: local file name;
                             --offset/--length: only that byte range)
                             (live progress on stderr: phase, bytes, %, speed, ETA;
                             plain lines every 10s when stderr is not a terminal;
                             --quiet / TESSERA_QUIET=1 hides it)
  {exe} delete <path>           Move a file (or <folder>/) to the trash; --purge deletes
                             permanently; needs --yes without a terminal
  {exe} share <path> [--ttl 24h] [--single-use] [--json]
                             Share a file with a signed link (default 24h,
                             longest 30 days; --single-use: one download)
  {exe} share --list | --revoke <id>
                             List your share links or revoke one immediately
  {exe} fetch <shared-url> [out]  Download a file from a share link
  {exe} mv <src> <dst>          Rename or move a stored file or folder
  {exe} optimize [prefix]       Repack under-filled 40 MiB blocks

More:
  {exe} find <pattern>          Search your files (--content for text search)
  {exe} versions <path>         List earlier versions of a file (kept on re-upload)
  {exe} trash list|restore|empty|rm <path>
  {exe} audit [path]            Verify durability of stored data
  {exe} rates [--json]          Live prices: storage, uploads, downloads (no login)
  {exe} usage [--by-folder] [--cost] [--json]
                             Storage usage; --cost adds the netted egress estimate
  {exe} index --rebuild         Rebuild the local metadata index
  {exe} config [--json]         Show or change settings
  {exe} version                 Print this build's version
  {exe} update [--check]        Install the latest release (SHA256SUMS-verified;
                             --check only reports)
	{exe} sync                    Keep registered folders in step with Tessera
  {exe} mount [prefix] <dir>    Mount Tessera files as a local drive
  {exe} unmount <dir>           Unmount a Tessera drive
  {exe} folder                  A normal folder that stays in sync
  {exe} service                 Background watcher for folder sync
  {exe} uninstall               Remove this binary and (optionally) local state
  {exe} secrets done           Delete the plaintext signup-secrets file after you saved the phrase
  {exe} phrase show             Reveal the phrase, if you saved an encrypted copy at an
                             interactive 'tessera login' (locked with a local phrase
                             password; signup never saves one)

Billing & account:
  {exe} account [--json]        Show account, balance, readiness and usage
  {exe} account delete [--yes]  Permanently delete your account and all files
                             (remaining balance is forfeited, no refunds)
  {exe} account purge-data [--yes]  Permanently delete all files, keep the account
  {exe} dashboard               Print a one-time browser login link (10 minutes)
  {exe} dashboard --logout-all  Sign out every browser session for this account
  {exe} topup <amount> [--asset <code>] [--invoice | --card | --x402]
                             Add funds (see 'tessera topup --minimums' for the
                             current range): a NOWPayments deposit address in
                             a chosen coin (USDC on Base by default; XMR, BTC,
                             ETH, USDT...), a browser invoice (--invoice), a
                             card payment on a hosted Airwallex page (--card,
                             USD, $5 minimum), or a USDC-on-Base x402 payment
                             (--x402, $1 minimum, signs with --x402-key or
                             $TESSERA_X402_PRIVATE_KEY).
                             A terminal also shows a deposit-address QR
                             (--no-qr to hide; --qr=address for the address
                             only). See 'tessera topup --help'.
  {exe} topup <amount> [--json] [--wait|--no-wait]
                             Machine-readable output; poll until a terminal state
  {exe} topup --coins           List coins accepted for top-ups
  {exe} topup --minimums [--asset <code>]
                             The current per-rail minimum and maximum, and a
                             coin's processor minimum for a deposit address
                             when it is higher
  {exe} login --billing-logout  End the email session (API key untouched)

Account readiness (shown by signup, login, status, account and usage):
  technical validation
                     one upload of up to 40 MiB and one download; the balance
                     stays $0.00 and Tessera covers the hosts. A larger file is
                     refused before anything is uploaded. After that, top up to
                     continue. With a balance, files of any size can be uploaded
  top up to continue
                     technical validation is used, or the balance is $0:
                     tessera topup 5
  ready              funded; uploads and downloads run normally
Other commands mention readiness only when an upload cannot run.
status prints "Account funded: yes/no" ("unknown" when the balance cannot be
read, e.g. no billing key on this machine). The low-level host-funding flag
(JSON key "ready") stays false until the first top-up, because during
technical validation Tessera covers the hosts; that is expected. Uploads and
downloads use the hosts the network returns; there is no preflight probe.

Indexer: https://index.tessera.storage
Docs:    https://tessera.storage
`
