The Windows resources of Meshly.exe: its icon (from the Meshly brand kit) and
version details. `rsrc_windows_amd64.syso` next to main.go is built from this
folder, and `go build` links it in automatically for Windows. To rebuild it:

    go run github.com/tc-hib/go-winres@v0.3.3 make --in winres/winres.json --out rsrc --arch amd64
