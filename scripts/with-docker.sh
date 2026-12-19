#!/usr/bin/env bash
# with-docker.sh COMMAND [ARG...]
#
# Runs COMMAND with a Docker daemon available, starting Colima first if there is
# none, and stopping it afterwards only if this run started it. A Docker that is
# already reachable (Colima, Docker Desktop, a remote daemon) is used as it is
# and left running.
#
#   COLIMA_PROFILE   the Colima profile to start (default: default). Set it in the
#                    environment for a machine with several profiles.
#   DOCKER_HOST      when set, the daemon is somebody's choice (a remote host for
#                    the other architecture, say): nothing is started or stopped.
#
# Nested use is safe: an inner call finds Docker already up, starts nothing and
# so stops nothing, which leaves the VM to the outermost call that started it.
set -u

profile="${COLIMA_PROFILE:-default}"
started=0

if [ -z "${DOCKER_HOST:-}" ] && ! docker info </dev/null >/dev/null 2>&1; then
  if ! command -v colima >/dev/null 2>&1; then
    echo "with-docker: Docker is not reachable and colima is not installed" >&2
    exit 1
  fi
  echo "with-docker: Docker is not running; starting Colima profile '$profile'" >&2
  colima start --profile "$profile" </dev/null || exit 1
  started=1
  # colima start also switches the docker CLI's current context; naming it here
  # keeps this command on the VM it started whatever that context was before.
  if [ "$profile" = default ]; then
    export DOCKER_CONTEXT=colima
  else
    export DOCKER_CONTEXT="colima-$profile"
  fi
fi

finish() {
  if [ "$started" = 1 ]; then
    echo "with-docker: stopping Colima profile '$profile', which this run started" >&2
    colima stop --profile "$profile" </dev/null || echo "with-docker: colima stop failed; stop it with: task colima:stop" >&2
  fi
}
# A signal must end the script normally so the EXIT trap still runs.
trap finish EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

"$@"
status=$?
exit "$status"
