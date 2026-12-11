# Encrypted datasets: client dumps a new developer can open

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

holt keeps the key (`secrets:`, an age team file, `holt secret rekey`) and,
through `datasets:`, fetches, checks, decrypts and loads the file. See the
README's Datasets section.

### Setup, done once by a current reader

```sh
holt dataset keygen UAG_DATA_KEY --to uag
for f in code.zip dump.sql.zip cache.tar.gz; do
  gpg -d "$f.gpg" > "$f" && holt dataset encrypt "$f" --key UAG_DATA_KEY && rm -P "$f"
  gcloud storage cp -n "$f.age" gs://pbx-shared-assets/shopware/utah-airguns/store/
done
```

```yaml
# the sw66-uag workspace file
secrets:
  recipients: [age1...mitch, age1...dhays]
  backends:
    uag: { type: age, file: uag.secrets.age }
  values:
    UAG_DATA_KEY: { from: uag }
datasets:
  uag-db:
    url: gs://pbx-shared-assets/shopware/utah-airguns/store/<dump>.sql.zip.age
    sha256: <printed by encrypt>
    key: UAG_DATA_KEY
    service: database
    run: funzip | mariadb -uroot -proot shopware
```

This replaces the justfile's `fetch`, its hash check, the gpg decrypt and
`_uag-key`. `sanitize.sql` and the store URL rewrite stay as a bootstrap step
with `after: uag-db`, so each new dump is sanitized,
and `holt snapshot` replaces the `sw66-uag-db:<key>` image cache.

### Adding a developer

1. The new developer runs `holt secret keygen` and sends the `age1...` it
   prints, or opens a PR that adds it to `recipients`.
2. Any current reader runs `holt secret rekey uag` and commits the change.

Nobody touches the bucket. This replaces the "send us your gpg key"
prerequisite in the README.

### Removing a developer

Remove their key from `recipients`, then run `holt dataset rotate UAG_DATA_KEY`.
It makes a new dataset key, encrypted to the remaining developers, and encrypts
every file that used the old one again, without writing it in clear. Upload the
new files, put their `url` and `sha256` in `datasets:` and commit with
`uag.secrets.age`, together. Each instance re-imports the rotated dump once,
since its sha256 is new. The removed developer may still hold a copy of the
data they already loaded; gpg has the same limit today.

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

## Not built yet

- Recipients from GitHub (`github:user`, read from `https://github.com/user.keys`).
  It is limited because holt reads `~/.ssh/id_ed25519` only when it has no
  passphrase, and most developers' keys have one.
- `datasets:` in a single repo's `holt.yml`. For now it is in workspace files
  only, like `bootstrap:`.
- Download progress over HTTP (gcloud shows its own for `gs://`).

Once the dump is restored, `holt snapshot` (after approving
`snapshot volume`) keeps other worktrees from decrypting and importing it
again. That would replace the `sw66-uag-db:<key>` image cache in the justfile.
