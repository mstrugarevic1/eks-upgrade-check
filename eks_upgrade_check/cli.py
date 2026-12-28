"""Command line: arguments, exit codes and main()."""

import argparse
import logging
import platform
import re
import sys
import warnings
from importlib.metadata import version

from eks_upgrade_check.checks import run_checks
from eks_upgrade_check.collect import ScanError, collect, log, validate_target
from eks_upgrade_check.report import build_report, render_json, render_terminal, use_color

EXIT_FAILED = 3  # failed scan or invalid input; the report sets 0, 1, 2 or 3 itself

SCAN_DESCRIPTION = """\
Checks an EKS cluster before a minor version upgrade and prints what blocks it, what to
look at, and the upgrade steps with exact versions and aws eks commands.
It is read-only: it only calls Get, List and Describe APIs, and prints commands without
running them.
Exit codes: 0 ready, 1 warnings only, 2 blockers, 3 a check could not run, the scan failed
or the input is invalid."""

SCAN_EXAMPLES = """\
examples:
  # current context, target = current + 1
  eks-upgrade-check scan

  # explicit context and target
  eks-upgrade-check scan --context prod --target-version 1.35

  # JSON for CI
  eks-upgrade-check scan -o json > report.json"""

UNIT_SECONDS = {"ns": 1e-9, "us": 1e-6, "µs": 1e-6, "ms": 1e-3, "s": 1, "m": 60, "h": 3600}
DURATION_PART = r"([0-9]+\.?[0-9]*|\.[0-9]+)(ns|us|µs|ms|s|m|h)"


class Parser(argparse.ArgumentParser):
    """argparse exits with 2 on invalid input, but 2 means "blockers" here."""

    def error(self, message: str):
        self.exit(EXIT_FAILED, f"error: {message}\n")


def parse_duration(text: str) -> float:
    """Convert a duration such as 5m, 30s or 1h30m to seconds."""
    if text != "0" and not re.fullmatch(f"({DURATION_PART})+", text):
        raise argparse.ArgumentTypeError(f'invalid duration "{text}"')
    seconds = sum(float(number) * UNIT_SECONDS[unit] for number, unit in re.findall(DURATION_PART, text))
    if seconds <= 0:
        raise argparse.ArgumentTypeError("must be greater than 0")
    return seconds


def build_parser() -> Parser:
    parser = Parser(
        prog="eks-upgrade-check", description="Read-only EKS upgrade readiness check", allow_abbrev=False
    )
    commands = parser.add_subparsers(dest="command", metavar="command")
    scan = commands.add_parser(
        "scan",
        help="Check whether an EKS cluster is ready for the next minor version",
        description=SCAN_DESCRIPTION,
        epilog=SCAN_EXAMPLES,
        formatter_class=argparse.RawDescriptionHelpFormatter,
        allow_abbrev=False,
    )
    not_in_kubeconfig = "when the kubeconfig cluster is not an EKS ARN or an eksctl name"
    scan.add_argument("--context", default="", help="kubeconfig context (default: current context)")
    scan.add_argument(
        "--target-version", default="", help="target Kubernetes minor version, e.g. 1.35 (default: current + 1)"
    )
    scan.add_argument("--cluster", default="", help=f"EKS cluster name, {not_in_kubeconfig}")
    scan.add_argument("--region", default="", help=f"AWS region, {not_in_kubeconfig}")
    scan.add_argument("-o", "--output", default="terminal", help="output format: terminal or json (default: terminal)")
    scan.add_argument(
        "--timeout", default="5m", type=parse_duration, help="timeout for the whole scan (default: 5m)"
    )
    scan.add_argument(
        "-v", "--verbose", action="store_true", help="log every API call and its duration to stderr"
    )
    commands.add_parser("version", help="Print version and build info", allow_abbrev=False)
    return parser


def set_up_logging(verbose: bool) -> None:
    """Show log lines and warnings, also those of the libraries, only with -v."""
    if not verbose:
        logging.basicConfig(handlers=[logging.NullHandler()])
        warnings.simplefilter("ignore")
        return
    logging.basicConfig(stream=sys.stderr, format="time=%(asctime)s level=%(levelname)s %(message)s")
    # Only this logger: the debug logs of the libraries can contain credentials.
    log.setLevel(logging.DEBUG)


def print_error(text: str) -> None:
    """Print an error on one line; a name from the kubeconfig can contain a line break."""
    print("error:", " ".join(text.split()), file=sys.stderr)


def run_scan(args: argparse.Namespace) -> int:
    """Run the scan, print the report and return its exit code."""
    set_up_logging(args.verbose)
    if args.output not in ("terminal", "json"):
        raise ScanError(f'--output must be terminal or json, got "{args.output}"')
    if args.target_version:
        validate_target(args.target_version)

    snap = collect(args.context, args.target_version, args.cluster, args.region, args.timeout)
    results = run_checks(snap) if snap.target else []
    report = build_report(snap, results)
    if args.output == "json":
        sys.stdout.write(render_json(report))
    else:
        sys.stdout.write(render_terminal(report, use_color()))
    return report["exit_code"]


def print_version() -> None:
    system = f"{platform.system().lower()}/{platform.machine()}"
    print(f"eks-upgrade-check {version('eks-upgrade-check')} (Python {platform.python_version()} {system})")


def main() -> int:
    parser = build_parser()
    args = parser.parse_args()
    if args.command == "version":
        print_version()
        return 0
    if args.command != "scan":
        parser.print_help()
        return 0
    try:
        return run_scan(args)
    except ScanError as err:
        print_error(str(err))
    except KeyboardInterrupt:
        return 130
    except Exception as err:
        # Python exits with 1 on an unhandled error, and 1 means "warnings only" here.
        log.debug(f"unexpected error: {err!r}")
        print_error("unexpected error")
    return EXIT_FAILED


if __name__ == "__main__":
    sys.exit(main())
