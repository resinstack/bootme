package boot

import (
	"errors"
	"net/url"
	"path"
	"strings"
	"text/template"

	"github.com/the-maldridge/bootme/plugin"
)

// Vars are available to cmdline and script templates.
type Vars struct {
	HTTPBase string
	MAC      string
	Arch     plugin.Arch
}

func expand(text string, v Vars) (string, error) {
	t, err := template.New("").Parse(text)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if err := t.Execute(&b, v); err != nil {
		return "", err
	}
	return b.String(), nil
}

// CheckTemplate reports syntax errors and unknown variables.
func CheckTemplate(text string) error {
	_, err := expand(text, Vars{HTTPBase: "http://192.0.2.1", MAC: "00:00:5e:00:53:01", Arch: plugin.ArchBIOS})
	return err
}

// IsURL reports whether a kernel or initrd value is already a URL.
func IsURL(s string) bool { return strings.Contains(s, "://") }

// DataPath turns a data directory reference into a clean relative path.
func DataPath(s string) string { return strings.TrimPrefix(path.Clean("/"+s), "/") }

func fileURL(base, ref string) (string, error) {
	if strings.ContainsAny(ref, "\r\n") {
		return "", errors.New("newline in kernel or initrd path")
	}
	if IsURL(ref) {
		return ref, nil
	}
	return base + "/files/" + (&url.URL{Path: DataPath(ref)}).EscapedPath(), nil
}

// Render produces the iPXE script for a decision.
func Render(d plugin.Decision, v Vars) (string, error) {
	if d.Script != "" {
		s, err := expand(d.Script, v)
		if err != nil {
			return "", err
		}
		if !strings.HasPrefix(s, "#!ipxe") {
			s = "#!ipxe\n" + s
		}
		return s, nil
	}
	if d.Kernel == "" {
		return "", errors.New("decision has neither script nor kernel")
	}

	kernel, err := fileURL(v.HTTPBase, d.Kernel)
	if err != nil {
		return "", err
	}
	cmdline, err := expand(d.Cmdline, v)
	if err != nil {
		return "", err
	}
	// A multi-line YAML value is still one kernel command line.
	cmdline = strings.TrimSpace(strings.NewReplacer("\r", "", "\n", " ").Replace(cmdline))

	args := []string{"kernel", kernel}
	// EFI kernels only see iPXE's initrds when told to look for them.
	if len(d.Initrd) > 0 && v.Arch != plugin.ArchBIOS && !strings.Contains(cmdline, "initrd=") {
		args = append(args, "initrd=initrd.magic")
	}
	if cmdline != "" {
		args = append(args, cmdline)
	}

	var b strings.Builder
	b.WriteString("#!ipxe\n" + strings.Join(args, " ") + "\n")
	for _, i := range d.Initrd {
		u, err := fileURL(v.HTTPBase, i)
		if err != nil {
			return "", err
		}
		b.WriteString("initrd " + u + "\n")
	}
	b.WriteString("boot\n")
	return b.String(), nil
}
