#!/usr/bin/env python3
# SPDX-License-Identifier: LGPL-3.0-or-later
"""Checks that codemeta.json agrees with CITATION.cff.

Usage: cffconvert -f codemeta | check-citation.py - codemeta.json

The first argument is CITATION.cff as cffconvert converts it to CodeMeta
("-" reads it from stdin), the second is codemeta.json. GitHub and Zenodo
read CITATION.cff, the ESCAPE OSSR reads codemeta.json, so both must name
the same software, authors, license, keywords, repository and site. The
script also checks the keys that the OSSR requires in codemeta.json, and
the form of softwareVersion and datePublished. It prints each difference as
<key>: <reason> and exits with 1 when there is one.
"""
import datetime
import json
import re
import sys

# The keys that the eOSSR metadata validator requires.
REQUIRED = ("name", "description", "author", "maintainer", "license",
            "softwareVersion", "datePublished", "readme")


def person(p):
    """Returns what both files say about an author."""
    affiliation = p.get("affiliation") or {}
    return {
        "givenName": p.get("givenName"),
        "familyName": p.get("familyName"),
        "@id": p.get("@id"),
        # cffconvert writes legalName, codemeta.json has name.
        "affiliation": affiliation.get("name") or affiliation.get("legalName"),
    }


def problems(cff, meta):
    """Returns the differences between the converted CITATION.cff and
    codemeta.json, and the defects of codemeta.json, as (key, reason)."""
    out = []
    for key in REQUIRED:
        if not meta.get(key):
            out.append((key, "missing in codemeta.json"))

    # CITATION.cff has the title for citations, "sind: Slurm in Docker";
    # codemeta.json has the name of the software.
    title, name = cff.get("name", ""), meta.get("name", "")
    if not name or not (title == name or title.startswith(name + ": ")):
        out.append(("name", f"title {title!r} of CITATION.cff does not "
                            f"start with the name {name!r}"))

    for key in ("license", "codeRepository", "url"):
        if cff.get(key) != meta.get(key):
            out.append((key, f"CITATION.cff has {cff.get(key)!r}, "
                             f"codemeta.json has {meta.get(key)!r}"))

    if cff.get("keywords", []) != meta.get("keywords", []):
        out.append(("keywords", "CITATION.cff and codemeta.json list "
                                "other keywords or another order"))

    authors = [person(p) for p in cff.get("author", [])]
    if authors != [person(p) for p in meta.get("author", [])]:
        out.append(("author", f"CITATION.cff has {authors}"))

    version = meta.get("softwareVersion")
    if version and not re.fullmatch(r"\d+\.\d+\.\d+", version):
        out.append(("softwareVersion", f"{version!r} is not X.Y.Z"))
    date = meta.get("datePublished")
    if date:
        try:
            datetime.date.fromisoformat(date)
        except ValueError:
            out.append(("datePublished", f"{date!r} is not YYYY-MM-DD"))
    return out


def load(path):
    if path == "-":
        return json.load(sys.stdin)
    with open(path, encoding="utf-8") as f:
        return json.load(f)


def main(cff_path, meta_path):
    found = problems(load(cff_path), load(meta_path))
    for key, reason in found:
        print(f"{key}: {reason}")
    return 1 if found else 0


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit(__doc__.split("\n\n")[1])
    sys.exit(main(sys.argv[1], sys.argv[2]))
