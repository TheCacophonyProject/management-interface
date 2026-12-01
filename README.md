# management-interface

This is a small web server which supports for management and
configuration of Cacophononator devices from the [The Cacophony
Project](https://cacophony.org.nz).

## Building

The static resources (e.g. CSS, JS and image files) and html templates are
embedded into the resulting Go binary with `go:embed`, so the TypeScript must
be compiled first (`make build` does this).

To build the management server for ARM (to run on a Raspberry Pi):
```
make
```

To build the management server to run on your development machine:
```
make build
```

For either case the resulting executable is `managementd`.

## Running on a DOC AI Cam

* Build for ARM (run `make`)
* Copy to the Pi: `scp managementd pi@[host]`
* SSH to Pi: `ssh pi@[host]`
* Stop the running management server: `sudo systemctl stop managementd.socket managementd`
* Run the development version: `sudo ./managementd`

## Releases

Releases are built using GitHub Actions. To create a release visit the
[repository on Github](https://github.com/TheCacophonyProject/management-interface/releases)
and create a release there.

For more about the mechanics of how releases work, see `.github/workflows/goreleaser.yml` and `.goreleaser.yml`.
