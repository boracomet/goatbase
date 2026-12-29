package studio

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"reflect"
	"strings"

	"goatbase/internal/release"
)

//go:embed data/icons.json
var iconData []byte

var icons = func() map[string]string {
	m := map[string]string{}
	if err := json.Unmarshal(iconData, &m); err != nil {
		panic(err)
	}
	return m
}()

const (
	btnMotion = "cursor-pointer space-x-2 text-center font-medium ease-[cubic-bezier(0.22,1,0.36,1)] duration-200 transition-[background-color,border-color,color,scale] [&:not([aria-haspopup],.raised-control-group>*)]:motion-safe:active:scale-[0.97] focus-ring "
	btnBase   = "relative inline-flex items-center justify-center " + btnMotion
	btnTiny   = " text-xs px-2.5 py-1 h-[26px] rounded-md"
	btnIcon   = " text-xs py-1 h-[26px] rounded-md hit-area-1 w-6.5 px-1"
	raised    = "control-surface-shadows border-0 raised-control-surface"
	gradient  = "bg-[linear-gradient(to_bottom,hsl(var(--colors-white)/0.015),hsl(var(--colors-black)/0.01))] "
	primary   = "control-surface-shadows border-0 bg-primary-solid " + gradient + "text-primary-solid-foreground shadow-[var(--button-shadow-raised)] hover:bg-[var(--primary-solid-hover)] data-[state=open]:bg-[var(--primary-solid-hover)]"
	danger    = "control-surface-shadows border-0 bg-destructive " + gradient + "text-destructive-foreground shadow-[var(--button-shadow-raised)] hover:bg-[var(--destructive-hover)] data-[state=open]:bg-[var(--destructive-hover)]"
	ghost     = "border control-surface-shadows text-foreground hover:bg-accent shadow-none data-[state=open]:bg-accent border-transparent"
	badge     = "inline-flex items-center gap-1 justify-center rounded-full whitespace-nowrap tracking-[0.07em] uppercase font-medium text-[9px] leading-none px-[5.5px] py-[3px] "
	fieldBase = "rounded-md border border-control hover:border-control-hover read-only:border-button bg-field file:border-0 file:bg-transparent file:text-sm file:font-medium placeholder:text-foreground-muted read-only:text-foreground-light focus:border-control-hover focus-ring disabled:cursor-not-allowed disabled:text-foreground-muted transition-colors duration-200 aria-[invalid=true]:bg-destructive-200 aria-[invalid=true]:border-destructive-400"
	selBase   = "flex cursor-pointer items-center justify-between border-0 ring-border-control focus-ring disabled:cursor-not-allowed disabled:opacity-50 transition-colors duration-200 gap-2 [&>span]:truncate text-left control-surface-shadows raised-control-surface "
	cell      = "transition-colors p-4 align-middle [&:has([role=checkbox])]:pr-0"
	menuItem  = "relative flex cursor-pointer select-none items-center rounded-item px-2 py-1.5 text-xs outline-hidden transition-colors hover:bg-overlay-hover hover:text-foreground focus:bg-overlay-hover focus:text-foreground data-disabled:pointer-events-none data-disabled:opacity-50 gap-x-2 w-full text-left"
)

// classes are the class lists of the design system's components.
var classes = map[string]string{
	"btn":               btnBase + raised + btnTiny,
	"btn-primary":       btnBase + primary + btnTiny,
	"btn-danger":        btnBase + danger + btnTiny,
	"btn-text":          btnBase + ghost + btnTiny,
	"btn-dashed":        btnBase + "control-surface-shadows text-foreground border border-dashed border-strong hover:border-control-hover bg-transparent data-[state=open]:border-control-hover" + btnTiny,
	"btn-pill":          btnBase + raised + " text-xs px-2.5 py-1 h-[26px] rounded-full font-mono tracking-tighter",
	"btn-icon":          btnBase + raised + btnIcon,
	"btn-icon-text":     btnBase + ghost + btnIcon,
	"btn-title":         btnBase + "border control-surface-shadows shadow-none data-[state=open]:bg-accent border-transparent h-[26px] rounded-md text-link-table-cell text-left text-sm min-w-0 p-0 hover:bg-transparent max-w-full title",
	"btn-block":         "relative w-full flex items-center justify-center " + btnMotion + primary + " text-sm leading-4 px-3 py-2 h-[34px] rounded-[calc(var(--radius-md)*(1+(34/26-1)*0.35))]",
	"btnicon":           "inline-flex items-center justify-center shrink-0 [&_svg]:h-[14px] [&_svg]:w-[14px] text-foreground-lighter",
	"btnicon-on":        "inline-flex items-center justify-center shrink-0 [&_svg]:h-[14px] [&_svg]:w-[14px] text-primary-solid-foreground/50",
	"badge":             badge + "bg-surface-75 text-foreground-light border border-strong",
	"badge-warning":     badge + "bg-warning/10 text-warning-600 border border-warning-500",
	"badge-destructive": badge + "bg-destructive/10 text-destructive border border-border-destructive",
	"badge-success":     badge + "bg-brand-default/10 text-brand-600 border border-brand-500",
	"card":              "overflow-hidden rounded-lg border bg-surface-100 text-card-foreground shadow-xs",
	"card-header":       "flex flex-col space-y-1.5 py-4 px-(--card-padding-x) border-b",
	"card-content":      "py-4 px-(--card-padding-x) border-b last:border-none",
	"table":             "group/table w-full caption-bottom text-sm",
	"thead":             "[&_tr]:border-b [&>tr]:bg-200",
	"tbody":             "[&_tr:last-child]:border-0 [:where(&)>tr]:hover:bg-surface-200",
	"tr":                "border-b group data-[state=selected]:bg-muted",
	"th":                "h-10 px-4 text-left align-middle heading-meta whitespace-nowrap text-foreground-lighter [&:has([role=checkbox])]:pr-0 transition-colors",
	"td":                cell,
	"input":             "flex w-full " + fieldBase + " text-sm leading-4 px-3 py-2 h-[34px]",
	"textarea":          "flex w-full " + fieldBase + " text-sm px-3 py-2 font-mono min-h-32",
	"select":            "flex w-full " + selBase + "text-sm leading-4 px-3 py-2 h-[34px] rounded-[calc(var(--radius-md)*(1+(34/26-1)*0.35))]",
	"select-tiny":       selBase + "text-xs px-2.5 py-1 h-[26px] rounded-md w-full pr-1.5!",
	"group":             "group/input-group relative items-center outline-hidden flex rounded-md border border-control hover:border-control-hover bg-field text-sm transition-colors duration-200 has-[[data-slot=input-group-control]:focus-visible]:outline-hidden has-[[data-slot=input-group-control]:focus-visible]:border-control-hover has-[[data-slot=input-group-control]:focus-visible]:ring-2 has-[[data-slot=input-group-control]:focus-visible]:ring-ring has-[[data-slot=input-group-control]:focus-visible]:ring-offset-2 has-[[data-slot=input-group-control]:focus-visible]:ring-offset-background",
	"group-input":       "placeholder:text-foreground-muted focus-ring transition-colors duration-200 text-xs px-2.5 pl-2 py-1 h-[26px] flex-1 block rounded-none border border-transparent -m-px bg-transparent shadow-none hover:border-transparent focus:border-transparent focus-visible:border-transparent focus-visible:ring-0 focus-visible:ring-offset-0 w-full",
	"group-icon":        "text-foreground-light flex h-auto cursor-text select-none items-center justify-center gap-2 text-sm [&>svg:not([class*='size-'])]:size-4 order-first pl-2",
	"switch":            "peer group/switch inline-flex shrink-0 cursor-pointer items-center rounded-full inset-ring inset-ring-black/10 transition-colors focus-ring data-disabled:cursor-not-allowed data-disabled:opacity-50 data-[checked]:bg-[var(--primary-bright-hover)] dark:data-[checked]:bg-primary-bright data-[unchecked]:bg-border-strong dark:data-[unchecked]:bg-border data-[unchecked]:inset-ring-border not-data-disabled:data-[unchecked]:active:bg-border-stronger dark:not-data-disabled:data-[unchecked]:active:bg-border-strong h-5 w-8.5 p-0.5",
	"switch-thumb":      "pointer-events-none block shrink-0 rounded-full bg-linear-to-b from-white to-neutral-100 shadow-lg data-[checked]:shadow-sm ring-0 inset-ring inset-ring-black/10 transition-[translate,width] duration-150 ease-[ease] size-4 group-not-data-disabled/switch:group-active/switch:w-5 data-[checked]:translate-x-[calc(--spacing(7.5)-100%)]",
	"label":             "text peer-disabled:cursor-not-allowed peer-disabled:opacity-70 text-sm transition-colors text-foreground flex gap-2 items-center wrap-break-word leading-normal",
	"label-light":       "text peer-disabled:cursor-not-allowed peer-disabled:opacity-70 text-foreground-light text-sm transition-colors leading-normal",
	"alert":             "relative w-full rounded-lg border p-4 bg-surface-200/25 border-default text-foreground overflow-hidden text-sm leading-normal @container",
	"link":              "underline transition underline-offset-2 decoration-inherit hover:decoration-foreground text-inherit hover:text-foreground",
	"menuitem":          menuItem,
	"menu":              "min-w-32 overflow-y-auto overflow-x-hidden rounded-md bg-overlay floating-surface-shadow-md p-1 text-foreground-light",
	"popover":           "rounded-md bg-overlay floating-surface-shadow-md text-popover-foreground outline-hidden p-0",
	"option":            "relative select-none rounded-item px-2 py-1.5 text-xs outline-hidden hover:bg-overlay-hover data-[selected=true]:bg-overlay-hover cursor-pointer flex items-center justify-between space-x-2 w-full",
	"dialog":            "relative z-50 w-full max-w-screen floating-surface-shadow-md data-[state=open]:animate-in data-[state=open]:zoom-in-95 sm:rounded-lg bg-dash-sidebar sm:align-middle sm:w-full",
	"overlay":           "bg-black/40 backdrop-blur-xs z-50 fixed inset-0 grid place-items-center overflow-y-auto py-8",
	"sheet-overlay":     "fixed inset-0 z-50 bg-alternative/90 backdrop-blur-xs",
	"sheet":             "fixed z-50 scale-100 bg-popover opacity-100 shadow-lg data-[state=open]:animate-in data-[state=open]:duration-300 data-[state=open]:slide-in-from-right h-full border-l inset-y-0 right-0 flex flex-col gap-0",
	"separator":         "shrink-0 bg-border-muted h-px w-full",
	"menusep":           "-mx-1 my-1 h-px bg-border-overlay",
	"empty":             "border border-dashed w-full bg-surface-100 rounded-lg px-4 py-10 flex flex-col items-center gap-y-6",
	"close":             "absolute right-4 top-4 rounded-xs opacity-70 transition-opacity hover:opacity-100 focus-ring disabled:pointer-events-none hit-area-6",
}

func icon(name string, size int, class ...string) template.HTML {
	body, ok := icons[name]
	if !ok {
		panic("no such icon: " + name)
	}
	stroke := "2"
	if len(class) > 1 {
		stroke = class[1]
	}
	extra := ""
	if len(class) > 0 && class[0] != "" {
		extra = " " + template.HTMLEscapeString(class[0])
	}
	return template.HTML(fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="%s" stroke-linecap="round" stroke-linejoin="round" class="lucide lucide-%s%s" aria-hidden="true">%s</svg>`, size, size, stroke, name, extra, body))
}

// dict builds the argument of a partial: {{template "x" dict "k" v}}.
func dict(kv ...any) (row, error) {
	if len(kv)%2 != 0 {
		return nil, fmt.Errorf("dict: odd number of arguments")
	}
	m := make(row, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		k, ok := kv[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict: key %v is not a string", kv[i])
		}
		m[k] = kv[i+1]
	}
	return m, nil
}

func (s *Studio) funcs() template.FuncMap {
	return template.FuncMap{
		"icon":    icon,
		"dict":    dict,
		"list":    func(v ...any) []any { return v },
		"asset":   func() string { return s.asset },
		"base":    func() string { return base },
		"lite":    func() bool { return s.lite != nil },
		"repo":    func() string { return Repo },
		"version": func() string { return release.Version },
		"cls": func(name string, extra ...string) (string, error) {
			c, ok := classes[name]
			if !ok {
				return "", fmt.Errorf("no such class list: %s", name)
			}
			return strings.TrimSpace(c + " " + strings.Join(extra, " ")), nil
		},
		"join":   func(v any, sep string) string { return strings.Join(strs(v), sep) },
		"plural": plural,
		"lower":  strings.ToLower,
		"if2": func(c any, a, b string) string {
			if c == true {
				return a
			}
			return b
		},
		"if3": func(c bool, a, b any) any {
			if c {
				return a
			}
			return b
		},
		// sticky keeps a table's last column in view.
		"sticky": func() string {
			return "[&_tr>*:last-child]:sticky [&_tr>*:last-child]:z-38 [&_tr>*:last-child]:right-0 [&_td:last-child]:bg-surface-100 [&_th:last-child]:bg-200"
		},
		"ops": func() map[string]string { return filterOps },
		"css": func(v string) template.CSS { return template.CSS(v) }, // only for widths built from numbers
		"add": func(a, b int) int { return a + b },
		"nav": func() [][2]string {
			out := [][2]string{{"Project Overview", base}, {"Table Editor", base + "/editor"}, {"SQL Editor", base + "/sql/new"}}
			for _, g := range s.databaseMenu() {
				for _, i := range g.Items {
					out = append(out, [2]string{"Database: " + i.Name, i.Href})
				}
			}
			out = append(out, [2]string{"Authentication: Users", base + "/auth/users"}, [2]string{"Storage: Files", base + "/storage/files"}, [2]string{"Realtime: Inspector", base + "/realtime/inspector"})
			if s.lite == nil {
				out = append(out, [2]string{"Edge Functions", base + "/functions"}, [2]string{"Advisors: Security", base + "/advisors/security"}, [2]string{"Integrations", base + "/integrations"})
			}
			return append(out, [2]string{"Project Settings", base + "/settings/general"})
		},
	}
}

// strs turns a text[] or json array column into strings.
func strs(v any) []string {
	switch v := v.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			if x != nil {
				out = append(out, fmt.Sprint(x))
			}
		}
		return out
	}
	return nil
}

func plural(v any, one string) string {
	n, end := int(reflect.ValueOf(v).Int()), "s"
	if n == 1 {
		end = ""
	} else if strings.HasSuffix(one, "x") {
		end = "es"
	}
	return fmt.Sprintf("%d %s%s", n, one, end)
}
