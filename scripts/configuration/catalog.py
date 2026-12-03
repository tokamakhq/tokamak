"""Build the service contract from live Go readers plus reviewed policy.

No environment files or secret values are read by this generator.
"""
import argparse
import json
import pathlib
import re

ROOT = pathlib.Path(__file__).resolve().parents[2]
SERVICES = ROOT / "tokamak-services/services"
POLICY = ROOT / "tokamak-services/config/policy.json"
OUTPUT = SERVICES / "contract/configenv/catalog.json"
SERVICE_NAMES = ("gateway", "auth", "core", "billing")
READ = re.compile(r'\b([\w.]*(?:[Ee]nv\w*|Getenv|LookupEnv)|hours|seconds)\s*\(\s*"([A-Z][A-Z0-9_]+)"')
TAG = re.compile(r'^\s*\w+\s+(\S+)\s+`env:"([A-Z][A-Z0-9_]+)([^"]*)"([^`]*)`')


def is_sensitive(key):
    # TOKENS below detects credentials; this key is a numeric inference budget.
    if key == "TOKAMAK_ROUTING_EXPECTED_OUTPUT_TOKENS":
        return False
    # PASSWORD below detects credentials; this key is an on/off switch for
    # the email-and-password sign-in form.
    if key == "PASSWORD_LOGIN_ENABLED":
        return False
    # Likewise a mode name: "keycloak" or "local" (Tokamak Lite).
    if key == "PASSWORD_DIRECTORY":
        return False
    return bool(re.search(r'SECRET|PASSWORD|PRIVATE_KEY|API_KEY$|ACCESS_KEY_ID$|SECRET_ACCESS_KEY$|TOKENS?(?:_(?:CURRENT|PREVIOUS|NEXT))?$|API_KEYS?$|INTERNAL_TOKENS?$|OPS_TOKENS?$|DSN$|ENCRYPTION_KEY(?:_PREVIOUS)?$|OTLP(?:_TRACES)?_HEADERS$', key))


def scan():
    entries = {}
    for service in SERVICE_NAMES:
        paths = sorted((SERVICES / service).rglob("*.go"))
        paths += sorted((SERVICES / "contract/serviceruntime").glob("*.go"))
        for path in paths:
            rel = path.relative_to(ROOT).as_posix()
            if path.name.endswith("_test.go") or "/configenv/" in rel:
                continue
            # Commands with distinct migration contracts are kept out of normal
            # service startup. They retain their documented legacy variables.
            if "/cmd/" in rel and f"/cmd/{service}/" not in rel:
                continue
            for line in path.read_text(encoding="utf-8").splitlines():
                if line.lstrip().startswith("//"):
                    continue
                tag = TAG.search(line)
                matches = list(READ.finditer(line))
                hits = [(m[2], m[1]) for m in matches]
                if tag:
                    hits.append((tag[2], "tag"))
                for key, reader in hits:
                    e = entries.setdefault((service, key), {
                        "service": service, "key": key, "type": "string",
                        "default": None, "required": False, "sources": [],
                    })
                    if rel not in e["sources"]:
                        e["sources"].append(rel)
                    if tag and key == tag[2]:
                        e["type"] = {"bool": "bool", "int": "int", "int64": "int", "float64": "float", "time.Duration": "duration"}.get(tag[1], "string")
                        default = re.search(r'envDefault:"([^"]*)"', tag[4])
                        e["default"] = default[1] if default else None
                        e["required"] = "notEmpty" in tag[3]
                    elif "bool" in reader.lower():
                        e["type"] = "bool"
                    elif "int" in reader.lower() or reader in ("hours", "seconds"):
                        e["type"] = "int"
                    elif "duration" in reader.lower():
                        e["type"] = "duration"
                    if reader != "tag" and e["default"] is None:
                        for match in matches:
                            if match[2] != key:
                                continue
                            literal = re.match(r'\s*,\s*(?:"([^"]*)"|(true|false|-?[0-9]+))\s*\)', line[match.end():])
                            if literal:
                                e["default"] = literal[1] if literal[1] is not None else literal[2]
    return entries


def build():
    policy = json.loads(POLICY.read_text(encoding="utf-8"))
    entries = scan()
    for service, keys in policy["dependency_keys"].items():
        for key in keys:
            entries.setdefault((service, key), {"service": service, "key": key, "type": "string", "default": None, "required": False, "sources": ["dependency-owned; see policy.json"]})
    for pair in policy["exclude"]:
        entries.pop(tuple(pair.split("/", 1)), None)
    for (service, key), e in sorted(entries.items()):
        prefix = f"TOKAMAK_{service.upper()}_"
        tail = key.removeprefix("TOKAMAK_")
        if tail.startswith(service.upper() + "_"):
            tail = tail[len(service) + 1:]
        e["runtime"] = prefix + tail
        e["sensitive"] = is_sensitive(key)
        e["lifecycle"] = "startup"
        e["required_when"] = []
        e.update(policy["overrides"].get(service + "/" + key, {}))
        # Never publish a credential fallback as a recommended default.
        if e["sensitive"]:
            e["default"] = None
        e["diagnostic"] = "{ENV}_" + e["runtime"].removeprefix("TOKAMAK_")
    return {"version": 1, "environments": ["dev", "stag", "prod"], "entries": list(sorted(entries.values(), key=lambda e: (e["service"], e["runtime"]))), "forbidden": policy["forbidden"]}


def artifacts(catalog):
    result = {OUTPUT: json.dumps(catalog, indent=2) + "\n"}
    retired = json.loads((ROOT / "tokamak-services/config/retired-keys.json").read_text(encoding="utf-8"))
    retirement_keys = set(retired["core"] + retired["admin"])
    for e in catalog["entries"]:
        if e["service"] == "core" and e["sensitive"]:
            retirement_keys.update([e["key"], e["runtime"]])
    retirement_keys.update(catalog["forbidden"]["core"])
    result[SERVICES / "core/internal/domain/adminconfig/retired.go"] = (
        "// Code generated by scripts/configuration/catalog.py; DO NOT EDIT.\n"
        "package adminconfig\n\n"
        "// RetiredKeys contains reviewed obsolete rows and deployment-owned credentials.\n"
        "// Values are deleted, never copied into ordinary settings or audit tables.\n"
        "var RetiredKeys = []string{\n" +
        "".join('\t"' + key + '",\n' for key in sorted(retirement_keys)) + "}\n"
    )
    doc = ["# Generated runtime configuration", "", "Generated by `python scripts/configuration/catalog.py`. Do not edit.", "", "Runtime names are service-prefixed. Diagnostics add DEV/STAG/PROD; values are never logged.", "Legacy names remain startup aliases except explicitly forbidden inputs. Conflicting aliases fail startup.", "Secrets have no generated defaults. Blank examples require operator input. Unset optional tuning uses code defaults.", ""]
    for service in SERVICE_NAMES:
        doc += [f"## {service}", "", "| Runtime name | Legacy reader | Type | Secret | Default | Required |", "|---|---|---|---|---|---|"]
        example = ["# Generated service-only example; uncomment intentional overrides.", "# Credentials are supplied separately, never copied from another environment.", "TOKAMAK_ENVIRONMENT=dev"]
        for e in catalog["entries"]:
            if e["service"] != service:
                continue
            required = "yes" if e["required"] else json.dumps(e["required_when"]) if e["required_when"] else "no"
            default = e["default"] if e["default"] is not None else "service default / unset"
            doc.append(f"| `{e['runtime']}` | `{e['key']}` | {e['type']} | {'yes' if e['sensitive'] else 'no'} | {default} | {required} |")
            example.append(f"# {e['runtime']}={e['default'] or ''}")
        doc.append("")
        result[ROOT / f"tokamak-services/config/generated/{service}.env.example"] = "\n".join(example) + "\n"
    result[ROOT / "tokamak-services/docs/reference/generated-environment.md"] = "\n".join(doc).rstrip() + "\n"
    return result


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--check", action="store_true")
    parser.add_argument("--base-ref", help="accepted for compatibility; unused")
    args = parser.parse_args()
    stale = []
    for path, text in artifacts(build()).items():
        if args.check:
            if not path.exists() or path.read_text(encoding="utf-8") != text:
                stale.append(str(path.relative_to(ROOT)))
        else:
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text, encoding="utf-8", newline="\n")
    if stale:
        raise SystemExit("Generated configuration drift: " + ", ".join(stale))


if __name__ == "__main__":
    main()
