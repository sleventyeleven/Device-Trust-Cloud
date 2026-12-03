package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/store"
)

// parseArgs is parse for commands that take positional arguments and flags in
// any order ("devices import FILE -prune"): the flag package alone stops at the
// first argument that is not a flag. Everything after "--" is positional.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := parse(fs, args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		consumed := args[:len(args)-len(rest)]
		if len(consumed) > 0 && consumed[len(consumed)-1] == "--" {
			return append(pos, rest...), nil
		}
		if len(rest) == 0 {
			return pos, nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

const devicesUsage = `usage: device-trust-webhook devices <command>

  import FILE [-prune] [-dry-run]   make the stored list match a file of HOSTNAME,SERIAL[,note] lines
                                    (FILE - reads stdin); only changed records are written
  add HOST SERIAL [NOTE]            add a device (-replace to change an existing one)
  remove HOST                       remove a device; it can no longer enroll or renew
  list [-n N]                       show the stored devices
  count                             how many devices are stored
  export                            print the list as HOSTNAME,SERIAL[,note] lines (import reads them back)

These manage the device list that lives in the datastore (serve -devices-from-store).
`

func cmdDevices(args []string, e env) error {
	if len(args) == 0 {
		return usageErr(e, "%s", strings.TrimRight(devicesUsage, "\n"))
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "import":
		return devicesImport(rest, e)
	case "add":
		return devicesAdd(rest, e)
	case "remove":
		return devicesRemove(rest, e)
	case "list":
		return devicesList(rest, e)
	case "count":
		return devicesCount(rest, e)
	case "export":
		return devicesExport(rest, e)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(e.stdout, devicesUsage)
		return nil
	}
	return usageErr(e, "unknown devices command %q\n\n%s", sub, strings.TrimRight(devicesUsage, "\n"))
}

// openStore opens the datastore for a devices command.
func openStore(db string) (store.Store, error) { return store.Open(db) }

func devicesImport(args []string, e env) error {
	fs := newFlags("devices import", e)
	db := dbFlag(fs, e)
	prune := fs.Bool("prune", false, "also remove stored devices that are not in the file (without it they are kept)")
	dry := fs.Bool("dry-run", false, "show what would change and write nothing")
	all := fs.Bool("v", false, "list every change, not just the first few")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageErr(e, "usage: device-trust-webhook devices import [-db target] [-prune] [-dry-run] FILE")
	}

	var r io.Reader = e.stdin
	name := "standard input"
	if pos[0] != "-" {
		f, err := os.Open(pos[0])
		if err != nil {
			return err
		}
		defer f.Close()
		r, name = f, pos[0]
	}
	devs, err := allowlist.Parse(&strictLimitReader{r: r, left: maxImportBytes}, name)
	if err != nil {
		return err
	}
	for _, d := range devs {
		if _, err := store.PrepareDevice(d); err != nil {
			return fmt.Errorf("%s: %s: %w", name, d.Hostname, err)
		}
	}
	if *prune && len(devs) == 0 {
		return errors.New("the file lists no devices, so -prune would remove every stored device; refusing")
	}

	st, err := openStore(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	diff, err := store.ImportDevices(context.Background(), st, devs, store.ImportOptions{Prune: *prune, DryRun: *dry})
	if err != nil {
		return err
	}
	printDiff(e.stdout, diff, *all)

	if *dry {
		fmt.Fprintf(e.stdout, "dry run: would add %d, change %d, remove %d, unchanged %d\n",
			len(diff.Add), len(diff.Change), len(diff.Remove), diff.Unchanged)
		return nil
	}
	fmt.Fprintf(e.stdout, "added %d, changed %d, removed %d, unchanged %d\n",
		len(diff.Add), len(diff.Change), len(diff.Remove), diff.Unchanged)
	if !*prune {
		if n, err := countMissing(context.Background(), st, devs); err == nil && n > 0 {
			fmt.Fprintf(e.stderr, "%d stored device(s) are not in the file and were kept (import with -prune to remove them)\n", n)
		}
	}
	return nil
}

func countMissing(ctx context.Context, st store.Devices, devs []allowlist.Device) (int, error) {
	n, err := st.CountDevices(ctx)
	if err != nil {
		return 0, err
	}
	return int(n) - len(devs), nil // after an import every listed device is stored
}

const diffLinesShown = 10

func printDiff(w io.Writer, d store.DeviceDiff, all bool) {
	show := func(n int) int {
		if all || n <= diffLinesShown {
			return n
		}
		return diffLinesShown
	}
	more := func(total int) {
		if shown := show(total); shown < total {
			fmt.Fprintf(w, "  ... and %d more (-v lists them all)\n", total-shown)
		}
	}
	for _, x := range d.Add[:show(len(d.Add))] {
		fmt.Fprintf(w, "+ %s %s\n", x.Hostname, x.Serial)
	}
	more(len(d.Add))
	for _, c := range d.Change[:show(len(d.Change))] {
		switch {
		case c.Old.Serial != c.New.Serial:
			fmt.Fprintf(w, "~ %s serial %s -> %s\n", c.New.Hostname, c.Old.Serial, c.New.Serial)
		default:
			fmt.Fprintf(w, "~ %s note changed\n", c.New.Hostname)
		}
	}
	more(len(d.Change))
	for _, x := range d.Remove[:show(len(d.Remove))] {
		fmt.Fprintf(w, "- %s\n", x.Hostname)
	}
	more(len(d.Remove))
}

func devicesAdd(args []string, e env) error {
	fs := newFlags("devices add", e)
	db := dbFlag(fs, e)
	replace := fs.Bool("replace", false, "replace the record if the host is already in the list with a different serial number or note")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return usageErr(e, "usage: device-trust-webhook devices add [-db target] [-replace] HOST SERIAL [NOTE]")
	}
	d, err := allowlist.NewDevice(pos[0], pos[1], strings.Join(pos[2:], " "))
	if err != nil {
		return err
	}
	if _, err := store.PrepareDevice(d); err != nil {
		return err
	}
	st, err := openStore(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	cur, found, err := st.GetDevice(ctx, d.Hostname)
	if err != nil {
		return err
	}
	switch {
	case found && cur == d:
		fmt.Fprintf(e.stdout, "%s is already in the list with that serial number and note\n", d.Hostname)
		return nil
	case found && !*replace:
		return fmt.Errorf("%s is already in the list (serial %s); use -replace to change it", d.Hostname, cur.Serial)
	}
	if err := st.PutDevice(ctx, d); err != nil {
		if errors.Is(err, store.ErrSerialInUse) {
			return fmt.Errorf("serial number %s already belongs to another device: %w", d.Serial, err)
		}
		return err
	}
	if found {
		fmt.Fprintf(e.stdout, "updated %s\n", d.Hostname)
	} else {
		fmt.Fprintf(e.stdout, "added %s\n", d.Hostname)
	}
	return nil
}

func devicesRemove(args []string, e env) error {
	fs := newFlags("devices remove", e)
	db := dbFlag(fs, e)
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageErr(e, "usage: device-trust-webhook devices remove [-db target] HOST")
	}
	st, err := openStore(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	ok, err := st.DeleteDevice(context.Background(), pos[0])
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s is not in the list", strings.ToUpper(strings.TrimSpace(pos[0])))
	}
	fmt.Fprintf(e.stdout, "removed %s; it can no longer enroll or renew, and /validate refuses its certificates\n", strings.ToUpper(strings.TrimSpace(pos[0])))
	return nil
}

func devicesList(args []string, e env) error {
	fs := newFlags("devices list", e)
	db := dbFlag(fs, e)
	n := fs.Int("n", 0, "show only the first n devices, by hostname (0 for all)")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || *n < 0 {
		return usageErr(e, "usage: device-trust-webhook devices list [-db target] [-n count]")
	}
	st, err := openStore(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	tw := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "HOSTNAME\tSERIAL\tNOTE")
	err = eachDevice(context.Background(), st, *n, func(d allowlist.Device) {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", d.Hostname, d.Serial, d.Note)
	})
	if err != nil {
		return err
	}
	return tw.Flush()
}

func devicesCount(args []string, e env) error {
	fs := newFlags("devices count", e)
	db := dbFlag(fs, e)
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usageErr(e, "usage: device-trust-webhook devices count [-db target]")
	}
	st, err := openStore(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	n, err := st.CountDevices(context.Background())
	if err != nil {
		return err
	}
	fmt.Fprintln(e.stdout, n)
	return nil
}

// devicesExport prints the list in the file format, so `devices import` reads it
// back and the file works as the -devices allowlist.
func devicesExport(args []string, e env) error {
	fs := newFlags("devices export", e)
	db := dbFlag(fs, e)
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usageErr(e, "usage: device-trust-webhook devices export [-db target]")
	}
	st, err := openStore(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	w := bufio.NewWriter(e.stdout)
	err = eachDevice(context.Background(), st, 0, func(d allowlist.Device) {
		if d.Note == "" {
			fmt.Fprintf(w, "%s,%s\n", d.Hostname, d.Serial)
		} else {
			fmt.Fprintf(w, "%s,%s,%s\n", d.Hostname, d.Serial, d.Note)
		}
	})
	if err != nil {
		return err
	}
	return w.Flush()
}

// eachDevice calls fn for the first limit devices (all if limit is 0), one page at a time.
func eachDevice(ctx context.Context, d store.Devices, limit int, fn func(allowlist.Device)) error {
	const page = 1000
	after, seen := "", 0
	for {
		want := page
		if limit > 0 && limit-seen < want {
			want = limit - seen
		}
		ds, err := d.ListDevices(ctx, after, want)
		if err != nil {
			return err
		}
		for _, x := range ds {
			fn(x)
		}
		seen += len(ds)
		if len(ds) < want || (limit > 0 && seen >= limit) {
			return nil
		}
		after = ds[len(ds)-1].Hostname
	}
}

// maxImportBytes is the largest list `devices import` reads.
const maxImportBytes = 64 << 20

// strictLimitReader reads at most left bytes and then fails, unlike io.LimitReader, which reports a clean end of file.
// An import cut off at the limit would take a half-read line for a device and, with -prune, remove every device
// after the cut.
type strictLimitReader struct {
	r    io.Reader
	left int64
}

func (l *strictLimitReader) Read(p []byte) (int, error) {
	if l.left <= 0 {
		// Only an end of file here means the input fitted exactly.
		var one [1]byte
		if n, err := l.r.Read(one[:]); n > 0 {
			return 0, fmt.Errorf("the device list is larger than %d MiB, which is more than an import reads", maxImportBytes>>20)
		} else if err != nil {
			return 0, err
		}
		return 0, io.ErrNoProgress
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	return n, err
}
