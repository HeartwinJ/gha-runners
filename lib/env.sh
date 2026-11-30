# shellcheck shell=bash
# Settings loader shared by the scripts. Precedence: environment > env file > script defaults.
#
# The env file is plain KEY=value lines (same format as a Docker Compose env_file). Only
# GHA_RUNNERS_* keys are read; blank lines and # comments are ignored; one pair of surrounding
# quotes is stripped. Default location: /etc/gha-runners/gha-runners.env
# (override with GHA_RUNNERS_ENV_FILE). `sudo` drops your shell's environment, so on a server the
# env file is the normal way to configure things.
gha_load_env() {
  local f=${GHA_RUNNERS_ENV_FILE:-/etc/gha-runners/gha-runners.env} line k v
  [[ -r $f ]] || return 0
  while IFS= read -r line || [[ -n $line ]]; do
    [[ $line =~ ^[[:space:]]*(export[[:space:]]+)?(GHA_RUNNERS_[A-Z0-9_]+)=(.*)$ ]] || continue
    k=${BASH_REMATCH[2]} v=${BASH_REMATCH[3]}
    [[ -n ${!k+x} ]] && continue
    if [[ $v =~ ^\"(.*)\"$ || $v =~ ^\'(.*)\'$ ]]; then v=${BASH_REMATCH[1]}; fi
    export "$k=$v"
  done < "$f"
  export GHA_RUNNERS_ENV_LOADED=$f # read by the scripts that source this file
}

# Scripts run under sudo; hand files they create back to the user who ran sudo.
gha_chown_back() { [[ -n ${SUDO_USER:-} && $EUID -eq 0 ]] && chown -R "$SUDO_USER:" "$@" 2>/dev/null || true; }
