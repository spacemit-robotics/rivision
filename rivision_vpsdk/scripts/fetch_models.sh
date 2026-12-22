#!/usr/bin/env bash
# ---------------------------------------------------------------------
# fetch_models.sh
#
# fetch the models that the examples need.  the weights are NOT in the
# repository (see models/README.md): this script downloads what is
# missing, and it verifies every file it writes.
#
# USAGE
#     ./scripts/fetch_models.sh --list
#     ./scripts/fetch_models.sh --check
#     ./scripts/fetch_models.sh --group core
#     ./scripts/fetch_models.sh --group core --group clip
#     ./scripts/fetch_models.sh --all
#
# THE ROOT
#     the paths of the manifest are relative to the root of the
#     repository, which is also the working directory that the examples
#     expect (they open "./models/...").
#
# THE SOURCE
#     every entry of models/models.json has a "source": an url, or null.
#     a null source means that the file has no public url that was
#     verified: it is either shipped in the repository ("location":
#     "repository") or provided by the deployment.  the script says so
#     WITHOUT failing for the second case (a missing optional model is
#     not an error of the script) and DOES fail for the first (a file of
#     the repository that is missing is a broken checkout).
#
# THE ARCHIVES
#     some models are only published inside a tarball (the FastVLM): the
#     entry names the archive, and the archive is downloaded once and
#     unpacked into the targets of its members.
#
# WHAT IT VERIFIES
#     the size always, and the md5 when the manifest records it.  a file
#     that is already there and matches is NOT downloaded again.
# ---------------------------------------------------------------------
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MANIFEST="${ROOT}/models/models.json"
ARCHIVE_CACHE="${ROOT}/models/.cache"

die() { echo "ERROR: $*" >&2; exit 1; }

command -v python3 >/dev/null 2>&1 || die "python3 is required (it reads the manifest)."
[ -f "${MANIFEST}" ] || die "the manifest is missing: ${MANIFEST}"

# the manifest is read with python3: it is json, and bash cannot parse it.
manifest_query() {
    python3 - "${MANIFEST}" "$@" <<'PY'
import json, sys
manifest = json.load(open(sys.argv[1]))
mode = sys.argv[2]

if mode == "list":
    for group, entry in manifest["groups"].items():
        print(f"{group:12s} {entry['description']}")
        for path in entry["models"]:
            info = manifest["models"].get(path, {})
            src = info.get("source") or "-"
            if info.get("archive"):
                src = "archive:" + info["archive"]
            elif info.get("location") == "repository":
                src = "repository"
            print(f"    {path:50s} {src}")
elif mode == "files":
    # every model of the selected groups, as
    # "path<TAB>source<TAB>size<TAB>md5<TAB>archive<TAB>location"
    # an empty field is printed as "-": bash `read` collapses the runs of
    # the IFS whitespace, so an empty field would shift the ones after it.
    def field(value):
        return "-" if value in (None, "") else str(value)
    groups = sys.argv[3:]
    for path, info in manifest["models"].items():
        if groups and info.get("group") not in groups:
            continue
        source = info.get("source") or ""
        archive = info.get("archive") or ""
        if archive:
            source = (manifest.get("archives", {}).get(archive, {}) or {}).get("source") or ""
        print("\t".join([
            path,
            field(source),
            field(info.get("size")),
            field(info.get("md5")),
            field(archive),
            field(info.get("location")),
        ]))
elif mode == "archive":
    # the metadata of one archive, as "source<TAB>size<TAB>md5"
    info = manifest.get("archives", {}).get(sys.argv[3], {}) or {}
    print("\t".join([
        info.get("source") or "-",
        str(info.get("size") or "-"),
        info.get("md5") or "-",
    ]))
PY
}

fetch() {
    local url="$1" out="$2"
    if command -v curl >/dev/null 2>&1; then
        curl -fL --progress-bar -o "${out}" "${url}"
    elif command -v wget >/dev/null 2>&1; then
        wget -q --show-progress -O "${out}" "${url}"
    else
        die "neither curl nor wget is available."
    fi
}

file_size() { stat -c%s "$1" 2>/dev/null || stat -f%z "$1"; }
file_md5() { md5sum "$1" 2>/dev/null | cut -d' ' -f1 || md5 -q "$1"; }

# 0 when the file is present and matches the manifest.
verify() {
    local path="$1" size="$2" md5="$3"
    [ -f "${path}" ] || return 1
    if [ -n "${size}" ] && [ "$(file_size "${path}")" != "${size}" ]; then
        return 1
    fi
    if [ -n "${md5}" ] && [ "$(file_md5 "${path}")" != "${md5}" ]; then
        return 1
    fi
    return 0
}

MODE=list
SELECT_GROUPS=()
while [ $# -gt 0 ]; do
    case "$1" in
        --list)  MODE=list ;;
        --check) MODE=check ;;
        --all)   MODE=fetch; SELECT_GROUPS=() ;;
        --group) [ $# -ge 2 ] || die "--group needs a value"; MODE=fetch; SELECT_GROUPS+=("$2"); shift ;;
        -h|--help) sed -n '/^# USAGE/,/^# WHAT IT VERIFIES/p' "${BASH_SOURCE[0]}" | sed 's/^# \?//'; exit 0 ;;
        *) die "unknown argument: $1 (see --help)" ;;
    esac
    shift
done

if [ "${MODE}" = list ]; then
    manifest_query list
    exit 0
fi

FILES="$(manifest_query files ${SELECT_GROUPS[@]+"${SELECT_GROUPS[@]}"})"
[ -n "${FILES}" ] || die "no model in the selected group(s)."

MISSING=0
PROVIDED=0
FETCHED=0
OK=0

# the archives that must be downloaded, in the order they are first needed.
ARCHIVES_TO_GET=()

# the first pass: what is already there, and which archives are needed.
PENDING=""
while IFS=$'\t' read -r path source size md5 archive location; do
    [ -n "${path}" ] || continue
    # the manifest prints an empty field as "-" (see manifest_query).
    [ "${source}" = - ] && source=""
    [ "${size}" = - ] && size=""
    [ "${md5}" = - ] && md5=""
    [ "${archive}" = - ] && archive=""
    [ "${location}" = - ] && location=""
    target="${ROOT}/${path}"
    if verify "${target}" "${size}" "${md5}"; then
        OK=$((OK + 1))
        echo "   ok       ${path}"
        continue
    fi
    if [ -n "${archive}" ]; then
        case " ${ARCHIVES_TO_GET[*]-} " in
            *" ${archive} "*) ;;
            *) ARCHIVES_TO_GET+=("${archive}") ;;
        esac
        PENDING+="${path}"$'\t'"${size:--}"$'\t'"${md5:--}"$'\t'"${archive}"$'\n'
        continue
    fi
    if [ -z "${source}" ]; then
        if [ "${location}" = repository ]; then
            MISSING=$((MISSING + 1))
            echo "   MISSING  ${path}   (it is part of the repository: check the checkout)" >&2
        else
            PROVIDED=$((PROVIDED + 1))
            echo "   provided ${path}   (no public url: the deployment provides it)"
        fi
        continue
    fi
    if [ "${MODE}" = check ]; then
        MISSING=$((MISSING + 1))
        echo "   MISSING  ${path}   <- ${source}"
        continue
    fi
    mkdir -p "$(dirname "${target}")"
    echo "   fetch    ${path}"
    if ! fetch "${source}" "${target}"; then
        echo "   FAILED   ${path}" >&2
        MISSING=$((MISSING + 1))
        continue
    fi
    if ! verify "${target}" "${size}" "${md5}"; then
        echo "   CORRUPT  ${path}: the size or the md5 does not match the manifest" >&2
        rm -f "${target}"
        MISSING=$((MISSING + 1))
        continue
    fi
    FETCHED=$((FETCHED + 1))
done <<< "${FILES}"

# the second pass: the archives (one download serves several files).
for archive in ${ARCHIVES_TO_GET[@]+"${ARCHIVES_TO_GET[@]}"}; do
    if [ "${MODE}" = check ]; then
        echo "   MISSING  archive ${archive}" >&2
        MISSING=$((MISSING + 1))
        continue
    fi
    IFS=$'\t' read -r a_source a_size a_md5 <<< "$(manifest_query archive "${archive}")"
    [ "${a_size}" = - ] && a_size=""
    [ "${a_md5}" = - ] && a_md5=""
    [ -n "${a_source}" ] && [ "${a_source}" != - ] || { echo "   FAILED   ${archive}: no source in the manifest" >&2; MISSING=$((MISSING + 1)); continue; }
    mkdir -p "${ARCHIVE_CACHE}"
    tarball="${ARCHIVE_CACHE}/${archive}"
    if ! verify "${tarball}" "${a_size}" "${a_md5}"; then
        echo "   fetch    ${archive}"
        if ! fetch "${a_source}" "${tarball}" || ! verify "${tarball}" "${a_size}" "${a_md5}"; then
            echo "   FAILED   ${archive}" >&2
            rm -f "${tarball}"
            MISSING=$((MISSING + 1))
            continue
        fi
    fi
    tmpdir="$(mktemp -d)"
    while IFS=$'\t' read -r path size md5 a_name; do
        [ "${a_name}" = "${archive}" ] || continue
        [ "${size}" = - ] && size=""
        [ "${md5}" = - ] && md5=""
        # the members of the archive are the paths of the manifest: the
        # tarball holds one top level directory, the manifest holds the
        # destination, so the member is matched by its basename.
        member_path="$(tar -tzf "${tarball}" | grep -E "/$(basename "${path}")$" | head -n 1)"
        if [ -z "${member_path}" ]; then
            echo "   FAILED   ${path}: it is not in ${archive}" >&2
            MISSING=$((MISSING + 1))
            continue
        fi
        tar -xzf "${tarball}" -C "${tmpdir}" "${member_path}"
        mkdir -p "$(dirname "${ROOT}/${path}")"
        mv -f "${tmpdir}/${member_path}" "${ROOT}/${path}"
        if verify "${ROOT}/${path}" "${size}" "${md5}"; then
            FETCHED=$((FETCHED + 1))
            echo "   unpacked ${path}"
        else
            echo "   CORRUPT  ${path}: the size or the md5 does not match the manifest" >&2
            rm -f "${ROOT}/${path}"
            MISSING=$((MISSING + 1))
        fi
    done <<< "$(printf '%s' "${PENDING}" | awk -F'\t' -v a="${archive}" '$4 == a')"
    rm -rf "${tmpdir}"
    # the archive is kept until every member is there.
    if [ "${MISSING}" -eq 0 ]; then
        rm -f "${tarball}"
        rmdir "${ARCHIVE_CACHE}" 2>/dev/null || true
    fi
done

echo
echo "summary: ${OK} present, ${FETCHED} fetched, ${PROVIDED} provided by the deployment, ${MISSING} missing"
[ "${MODE}" = check ] && [ "${MISSING}" -gt 0 ] && exit 1
exit 0
