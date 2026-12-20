#!/usr/bin/env bash
set -euo pipefail

mode=${1:-setup}
case "$mode" in
  setup|keys-only) ;;
  *) echo 'Usage: build.sh [setup|keys-only]' >&2; exit 2 ;;
esac
public_keys=(
  'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIM5uwEEHZ2mhO1LGOYPszwKkD7Kfgg5yTlHB1qEhbjlf luke-mac'
  'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICjl6Pt92zkPhltXzmWZTDsclpSm1pMt9E3ZdDdbBAEV apple@luke-pro.local'
)
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
for i in "${!public_keys[@]}"; do
  printf '%s\n' "${public_keys[i]}" > "$stage/luke-$i.pub"
  ssh-keygen -lf "$stage/luke-$i.pub"
done

remote_command=$(printf ' %q' "$mode" "${public_keys[@]}")
ssh -o BatchMode=yes -o ConnectTimeout=15 51tokens "bash -se --$remote_command" <<'REMOTE'
set -euo pipefail
mode=$1
shift
account_home=/home/luke
login_shell=/usr/local/bin/luke-shell
sandbox_config=/etc/luke-sandbox
keys=/etc/ssh/luke_authorized_keys
dropin=/etc/ssh/sshd_config.d/91-luke-sandbox.conf

exec 9>/run/lock/vps-luke-deploy.lock
flock -n 9
remote_stage=$(mktemp -d /etc/ssh/.luke-deploy.XXXXXX)
trap 'rm -rf "$remote_stage"' EXIT

update_keys() {
  local key entry
  local staged_keys="$remote_stage/authorized_keys"
  : > "$staged_keys"
  if test -f "$keys"; then
    awk '{print}' "$keys" > "$staged_keys"
  fi
  for key in "$@"; do
    entry="restrict,pty $key"
    if ! grep -Fxq -- "$entry" "$staged_keys"; then
      printf '%s\n' "$entry" >> "$staged_keys"
    fi
  done
  ssh-keygen -lf "$staged_keys"
  if ! cmp -s "$staged_keys" "$keys"; then
    chmod 644 "$staged_keys"
    mv -T -- "$staged_keys" "$keys"
  fi
}

if [[ "$mode" == keys-only ]]; then
  test "$(getent passwd luke | cut -d: -f6-7)" = "$account_home:$login_shell"
  test -f "$keys"
  update_keys "$@"
  exit
fi

command -v bwrap >/dev/null
test -x /usr/lib/openssh/sftp-server
if getent passwd luke >/dev/null; then
  test "$(getent passwd luke | cut -d: -f6-7)" = "$account_home:$login_shell"
fi

cat > "$remote_stage/luke-shell" <<'SHELL'
#!/bin/bash -p
set -euo pipefail
umask 077
test "$(id -un)" = luke
# Keep SSH job control and require the kernel to block unprivileged terminal injection.
test "$(cat /proc/sys/dev/tty/legacy_tiocsti)" = 0
case "$#:${1:-}" in
  0:) set -- --login ;;
  2:-c) ;;
  *) exit 2 ;;
esac
exec /usr/bin/bwrap --unshare-all --unshare-user --disable-userns --cap-drop ALL --die-with-parent \
  --clearenv --setenv HOME /home/luke --setenv USER luke --setenv LOGNAME luke \
  --setenv PATH /usr/bin:/bin --setenv SHELL /bin/bash --setenv TERM "${TERM:-dumb}" \
  --setenv LANG C.UTF-8 --hostname luke \
  --ro-bind /usr/bin /usr/bin --ro-bind /usr/lib /usr/lib \
  --ro-bind /usr/lib64 /usr/lib64 --ro-bind /usr/share /usr/share \
  --symlink usr/bin /bin --symlink usr/lib /lib --symlink usr/lib64 /lib64 \
  --ro-bind /etc/luke-sandbox/passwd /etc/passwd --ro-bind /etc/luke-sandbox/group /etc/group \
  --proc /proc --dev /dev --tmpfs /tmp --bind /home/luke /home/luke \
  --chdir /home/luke -- /bin/bash "$@"
SHELL
install -m 755 "$remote_stage/luke-shell" "$login_shell"

if ! getent passwd luke >/dev/null; then
  test ! -e "$account_home" && test ! -L "$account_home"
  useradd --create-home --home-dir "$account_home" --user-group --shell "$login_shell" luke
fi
test "$(id -Gn luke)" = luke
test "$(stat -c '%U:%G:%F' "$account_home")" = 'luke:luke:directory'
chmod 700 "$account_home"

install -d -m 755 "$sandbox_config"
getent passwd luke | awk -F: 'BEGIN {OFS=FS} {$7="/bin/bash"; print}' > "$sandbox_config/passwd"
getent group luke > "$sandbox_config/group"
chmod 644 "$sandbox_config"/{passwd,group}

runuser -u luke -- "$login_shell" -c '
  set -eu
  test "$(id -un)" = luke
  test "$PWD" = /home/luke
  probe=$(mktemp /home/luke/.isolation-test.XXXXXX)
  trap "rm -f -- \"$probe\"" EXIT
  printf "ok\n" > "$probe"
  test "$(cat "$probe")" = ok
  test "$(ls -A /home)" = luke
  test ! -e /root
  test ! -w /usr/bin
  grep -Eq "^NoNewPrivs:[[:blank:]]+1$" /proc/self/status
  test "$(grep -c : /proc/net/dev)" = 1
  grep -Eq "^[[:blank:]]*lo:" /proc/net/dev
' 9>&-
sftp -q -b - -D "runuser -u luke -- $login_shell -c /usr/lib/openssh/sftp-server" 9>&- <<'SFTP'
pwd
ls /home
SFTP

# Keep the standard account checks without starting a user service manager outside the sandbox.
cat > "$remote_stage/pam" <<'PAM'
auth    required pam_deny.so
account required pam_nologin.so
account include  common-account
session required pam_loginuid.so
session optional pam_keyinit.so force revoke
session required pam_limits.so
session required pam_unix.so
PAM
install -m 644 "$remote_stage/pam" /etc/pam.d/sshd-luke
cat > "$remote_stage/luke.conf" <<'SSHD'
Match User luke
    AuthorizedKeysFile /etc/ssh/luke_authorized_keys
    AuthenticationMethods publickey
    PAMServiceName sshd-luke
    PasswordAuthentication no
    KbdInteractiveAuthentication no
    DisableForwarding yes
    PermitTunnel no
    PermitUserRC no
Match all
SSHD
install -m 644 "$remote_stage/luke.conf" "$dropin"
/usr/sbin/sshd -t
effective=$(/usr/sbin/sshd -T -C user=luke,host=localhost,addr=127.0.0.1,lport=22222)
for setting in 'port 22222' 'authenticationmethods publickey' 'pamservicename sshd-luke' 'passwordauthentication no' \
  'kbdinteractiveauthentication no' 'disableforwarding yes' 'permituserrc no' \
  'authorizedkeysfile /etc/ssh/luke_authorized_keys'; do
  grep -Fxq "$setting" <<< "$effective"
done
update_keys "$@"
systemctl reload ssh.service
REMOTE

target=$(ssh -G 51tokens 2>/dev/null | awk '$1 == "hostname" { print $2; exit }')
# The Mac only needs the public keys to check that sshd recognizes them.
for key_file in "$stage"/luke-*.pub; do
  ssh -vv -T -p 22222 -i "$key_file" -o IdentityAgent=none -o IdentitiesOnly=yes \
    -o BatchMode=yes -o StrictHostKeyChecking=yes -o ConnectTimeout=15 \
    "luke@$target" true > "$stage/offer.log" 2>&1 || true
  if ! grep -F 'Server accepts key:' "$stage/offer.log"; then
    tail -n 18 "$stage/offer.log" >&2
    exit 1
  fi
done
