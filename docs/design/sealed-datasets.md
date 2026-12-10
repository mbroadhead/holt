# Sealed datasets: client dumps a new developer can open

## The problem

pmtbox-shopware-dev keeps Utah Airguns' staging code and database dump in
`gs://pbx-shared-assets/shopware/utah-airguns/store/`, each file gpg-encrypted
to two people (`uag_gpg_keys`). The bucket grant and who can read the data are
the same list of people. Adding a reader means someone already on the list
decrypts every file, encrypts it again to the new key, uploads it, and updates
the hashes. The cost of adding one person grows with the data, and the old
files can never be opened by them unless that is done.

## The fix: envelope encryption, with holt holding the small key

Encrypt each file once, to a **dataset key**: an age key made only for this
data. Keep that key as a holt secret, encrypted to the developers. The large
files are written once. Changing who can read them rewraps about 1 KB in git.

```
utahairguns_staging.sql.zip.age   --encrypted to-->  dataset key age1uag...   (bucket, written once)
AGE-SECRET-KEY-1... (UAG_DATA_KEY) --encrypted to-->  [mitch, dhays, newdev]   (uag.secrets.age, in git)
```

holt already does the second line: `secrets.recipients`, an `age` team
backend, `holt secret rekey`, and `holt exec`, which hands the value to a
command. No holt change is needed.

### Setup, done once by a current reader

```sh
age-keygen -o uag-data.key                     # prints the dataset recipient age1...
for f in code.zip dump.sql.zip cache.tar.gz; do
  gpg -d "$f.gpg" | age -r age1<dataset> -o "$f.age"
  gcloud storage cp -n "$f.age" gs://pbx-shared-assets/shopware/utah-airguns/store/
done
holt secret set UAG_DATA_KEY --to uag < uag-data.key && rm -P uag-data.key
```

```yaml
# pmtbox-shopware-dev/holt.yml
secrets:
  recipients:          # developers' holt keys (holt secret keygen)
    - age1...mitch
    - age1...dhays
  backends:
    uag: { type: age, file: uag.secrets.age }
  values:
    UAG_DATA_KEY: { from: uag }
```

`just sw66-uag-setup` keeps its `fetch` and its hash check. Only the decrypt
step changes:

```sh
# was: gpg --quiet --decrypt "$sql" | funzip | sql
age -d -i <(printf '%s\n' "$UAG_DATA_KEY") "$sql" | funzip | sql
```

It runs as `holt exec -- just sw66-uag-setup`, or bootstrap calls it the same
way. Each decrypt is written to holt's audit log (`holt secret log`).

### Adding a developer

1. The new developer runs `holt secret keygen` and sends the `age1...` it
   prints, or opens a PR that adds it to `recipients`.
2. Any current reader runs `holt secret rekey uag` and commits the change.

Nobody touches the bucket. This replaces the "send us your gpg key"
prerequisite in the README.

### Removing a developer

`rekey` without them stops them reading the next dataset key, but they may
already have the old one, and possibly a copy of the data. Make a new dataset
key with the next dump. gpg has the same limit today. If someone leaves on
bad terms, re-encrypt right away.

## Alternatives considered

| Option | Adding a developer | Weakness |
|---|---|---|
| gpg to each person (today) | decrypt, re-encrypt, upload every file | cost grows with the data; GPG tooling and passphrases |
| Dataset key in a holt age team file (recommended) | rekey 1 KB, commit | removing someone means a new key and new uploads |
| Dataset key in GCP Secret Manager: `UAG_DATA_KEY: { from: gcp:uag-data-key }` | grant `secretAccessor` (e.g. in pbx's `just onboard-developer`) | access is GCP IAM only, so anyone who can change org IAM can read it; no recipient list in git |
| Bucket IAM / CMEK alone | grant the bucket | no protection beyond the bucket; a copy is readable by anyone who downloads it |

The Secret Manager row needs no new holt code either. If onboarding should be
a single Google group membership, use it with `keep: age`, so a developer
keeps working offline.

## Optional later work in holt (not needed for this)

- `holt secret decrypt NAME < in > out`, using the age library holt already
  vendors, so developers need no `age` CLI. Small, but the CLI is a
  `brew install age` away.
- Recipients from GitHub (`github:user`, read from `https://github.com/user.keys`).
  It is limited because holt reads `~/.ssh/id_ed25519` only when it has no
  passphrase, and most developers' keys have one.
- A `datasets:` section (`url`, `sha256`, `key`, `restore`) that would replace
  the justfile's `fetch` and hash helpers. Wait until a second repo needs it.

Once the dump is restored, `holt snapshot` (after approving
`snapshot volume`) keeps other worktrees from decrypting and importing it
again. That would replace the `sw66-uag-db:<key>` image cache in the justfile.
