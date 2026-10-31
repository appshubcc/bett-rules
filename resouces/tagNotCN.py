import argparse
import os


def load_targets(path):
    targets = set()
    with open(path, "r", encoding="utf-8") as f:
        for line in f:
            clean = line.split("#")[0].strip().lower()
            if clean:
                targets.add(clean)
    return targets


def rule_value(rule):
    for prefix in ("domain:", "full:"):
        if rule.startswith(prefix):
            return rule[len(prefix):]
    if ":" in rule:
        return None
    return rule


def tag_file(path, targets, found):
    with open(path, "r", encoding="utf-8") as f:
        lines = f.readlines()
    changed = 0
    for i, line in enumerate(lines):
        body, sep, comment = line.rstrip("\n").partition("#")
        parts = body.split()
        if not parts or parts[0].startswith("include:"):
            continue
        value = rule_value(parts[0].lower())
        if value not in targets:
            continue
        found.add(value)
        if "@!cn" in parts[1:]:
            continue
        tagged = " ".join(parts + ["@!cn"])
        lines[i] = tagged + (" " + sep + comment if sep else "") + "\n"
        changed += 1
    if changed:
        with open(path, "w", encoding="utf-8") as f:
            f.writelines(lines)
    return changed


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--list", required=True)
    parser.add_argument("--data", required=True)
    args = parser.parse_args()

    targets = load_targets(args.list)
    found = set()
    total = 0
    for name in sorted(os.listdir(args.data)):
        path = os.path.join(args.data, name)
        if os.path.isfile(path):
            total += tag_file(path, targets, found)
    print(f"Tagged {total} rules with @!cn")
    for missing in sorted(targets - found):
        print(f"::warning::{missing} not found in community data")


if __name__ == "__main__":
    main()
