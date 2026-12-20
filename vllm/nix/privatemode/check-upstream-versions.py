"""Compare the serving lock with the versions in upstream's CUDA image.

The Nix image resolves its Python dependencies from the vLLM wheel's metadata
instead of running upstream's Dockerfile. Upstream's image can still ship other
versions, such as the NCCL that its Dockerfile installs over Torch's pin. This
check fails when runtime-wheels.json differs from an exact pin in upstream's
CUDA requirements (a KV connector pin only if the lock ships that connector)
or from a Dockerfile version the lock covers, or when the
Dockerfile has an argument whose value upstream-versions.json has not reviewed.
The Dockerfile's arguments are read from docker/versions.json.

Usage: python3 nix/privatemode/check-upstream-versions.py [<repository root>]
"""

import json
import re
import sys
from pathlib import Path

REQUIREMENTS = (
    "requirements/common.txt",
    "requirements/cuda.txt",
    "requirements/kv_connectors.txt",
)
# Upstream's default image installs no KV connectors (INSTALL_KV_CONNECTORS),
# and update-runtime-lock.py adds only NIXL. A pin here counts only for a
# package the lock ships.
OPTIONAL_REQUIREMENTS = ("requirements/kv_connectors.txt",)
# The target of update-runtime-lock.py's resolution.
PYTHON = "3.14"
MARKER_ENVIRONMENT = {
    "platform_machine": "x86_64",
    "platform_system": "Linux",
    "sys_platform": "linux",
    "os_name": "posix",
    "python_version": PYTHON,
    "python_full_version": f"{PYTHON}.0",
    "platform_python_implementation": "CPython",
    "implementation_name": "cpython",
    "extra": "",
}
REQUIREMENT = re.compile(
    r"^([A-Za-z0-9][A-Za-z0-9._-]*)(?:\[[^\]]*\])?\s*([^;]*?)\s*(?:;\s*(.*))?$"
)
MARKER_TOKEN = re.compile(
    r"\s*(?:(\()|(\))|(and|or)\b|(not in|in|==|!=|<=|>=|<|>)"
    r"|'([^']*)'|\"([^\"]*)\"|([a-z_]+))"
)


def canonical(name):
    return re.sub(r"[-_.]+", "-", name).lower()


def release(version):
    """The version without its local part (2.11.0+cu130 is 2.11.0)."""
    return version.split("+")[0]


def _compare(left, operator, right):
    if operator in ("in", "not in"):
        return (left in right) == (operator == "in")
    if re.fullmatch(r"[0-9.]+", left) and re.fullmatch(r"[0-9.]+", right):
        left, right = (tuple(map(int, v.split("."))) for v in (left, right))
    return {
        "==": left == right,
        "!=": left != right,
        "<": left < right,
        "<=": left <= right,
        ">": left > right,
        ">=": left >= right,
    }[operator]


def marker_applies(marker):
    """Evaluate a PEP 508 environment marker for the image's platform."""
    tokens, position = [], 0
    while position < len(marker.rstrip()):
        match = MARKER_TOKEN.match(marker, position)
        if not match:
            raise ValueError(f"unsupported marker: {marker}")
        position = match.end()
        opening, closing, boolean, operator, single, double, variable = match.groups()
        if variable is not None:
            tokens.append(("value", MARKER_ENVIRONMENT[variable]))
        elif single is not None or double is not None:
            tokens.append(("value", single if single is not None else double))
        else:
            tokens.append(("symbol", opening or closing or boolean or operator))

    def expression(i):
        value, i = conjunction(i)
        while i < len(tokens) and tokens[i] == ("symbol", "or"):
            right, i = conjunction(i + 1)
            value = value or right
        return value, i

    def conjunction(i):
        value, i = atom(i)
        while i < len(tokens) and tokens[i] == ("symbol", "and"):
            right, i = atom(i + 1)
            value = value and right
        return value, i

    def atom(i):
        if tokens[i] == ("symbol", "("):
            value, i = expression(i + 1)
            return value, i + 1
        (_, left), (_, operator), (_, right) = tokens[i : i + 3]
        return _compare(left, operator, right), i + 3

    return expression(0)[0]


def requirement_pins(root):
    """Exact pins of upstream's CUDA requirements for the image's platform."""
    for path in REQUIREMENTS:
        for line in (root / path).read_text().splitlines():
            line = line.split("#")[0].strip()
            if not line or line.startswith("-"):
                continue
            match = REQUIREMENT.match(line)
            if not match:
                raise ValueError(f"{path}: unsupported requirement: {line}")
            name, specifiers, marker = match.groups()
            if marker and not marker_applies(marker):
                continue
            for specifier in specifiers.split(","):
                specifier = specifier.strip()
                if specifier.startswith("==") and not specifier.startswith("==="):
                    yield path, name, specifier[2:].strip()


def problems(root):
    package = root / "nix" / "privatemode"
    lock = {
        canonical(wheel["name"]): wheel["version"]
        for wheel in json.loads((package / "runtime-wheels.json").read_text())
    }
    reviewed = json.loads((package / "upstream-versions.json").read_text())
    for path, name, pinned in requirement_pins(root):
        locked = lock.get(canonical(name))
        if locked is None and path in OPTIONAL_REQUIREMENTS:
            continue
        if locked is None or release(locked) != release(pinned):
            yield f"{path} pins {name}=={pinned}, the lock has {locked or 'none'}"

    # Generated by upstream from the Dockerfile's arguments and their defaults.
    variables = json.loads((root / "docker" / "versions.json").read_text())["variable"]
    arguments = {name: variable["default"] for name, variable in variables.items()}
    cuda = arguments.get("CUDA_VERSION", "")
    # Versions the lock must ship as well. A checked argument is not reviewed.
    checked = {
        "CUDA_VERSION": (
            "nvidia-cuda-runtime",
            lambda locked: locked.split(".")[:2] == cuda.split(".")[:2],
        ),
        "NCCL_VERSION": (
            f"nvidia-nccl-cu{cuda.split('.')[0]}",
            lambda locked: release(locked) == arguments["NCCL_VERSION"],
        ),
        "PYTHON_VERSION": (None, lambda _: arguments["PYTHON_VERSION"] == PYTHON),
    }
    for name, value in sorted(arguments.items()):
        upstream = f"docker/versions.json has {name}={value}"
        if name in checked:
            wheel, matches = checked[name]
            locked = lock.get(wheel) if wheel else PYTHON
            if locked is None or not matches(locked):
                yield f"{upstream}, the lock has {wheel or 'Python'} {locked or 'none'}"
        elif name not in reviewed:
            yield f"{upstream}, which upstream-versions.json does not review"
        elif reviewed[name]["value"] != value:
            yield (
                f"{upstream}, upstream-versions.json reviewed "
                f"{reviewed[name]['value']} ({reviewed[name]['reason']})"
            )
    for name in sorted(set(reviewed) - set(arguments)):
        yield f"upstream-versions.json reviews {name}, versions.json lacks it"


def main():
    root = Path(sys.argv[1] if len(sys.argv) > 1 else ".").resolve()
    found = list(problems(root))
    for problem in found:
        print(f"Error: {problem}", file=sys.stderr)
    if found:
        sys.exit(1)
    print("The serving lock matches upstream's image versions.")


if __name__ == "__main__":
    main()
