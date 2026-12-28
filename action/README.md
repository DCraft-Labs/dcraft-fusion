# Check of a pull request

Keep the settings of an installation in a repository (`dcraft export settings`). This action then shows for each pull
request what it would change, and tries changed tables and transforms on sample rows of the source. It saves nothing.
The result holds names of tables and columns and numbers of rows, never values of rows.

```yaml
on:
  pull_request:
    paths: ["settings/**"]
permissions:
  contents: read
  pull-requests: write # only for comment: "true"
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v5
      - uses: YOUR-ORGANISATION/YOUR-COPY/action@COMMIT # or ./path/to/this/folder
        with:
          folder: settings
          url: https://dcraft.example.com
          user: ${{ secrets.DCRAFT_USER }}
          password: ${{ secrets.DCRAFT_PASSWORD }}
          image: REGISTRY/PLATFORM-IMAGE@sha256:DIGEST
          comment: "true"
```

- The user needs the right to read the settings and `connections:update`, which the installation asks for before it tries
  a change on rows. It has no way to say "check only", so keep its password as safe as that of a person.
- The runner must reach the installation. When that is only possible inside your network, use a runner of your own.
- Do not use `pull_request_target` with the files of the pull request: strangers could then use your secrets.
- `strict: "true"` also fails when a change is possible but a person has to agree to it, such as a new key.
- A pull request from a fork gets no secrets. The check then fails and says so.
- After the merge, `dcraft apply settings --yes` brings the change into the installation. A change that needs a person is
  refused there too, and has to be made at a terminal or on the screen.
