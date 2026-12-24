#!/bin/sh
set -eu

label=io.github.ChrAlpha.sjtu-pan-authd.watch
domain=gui/$(id -u)
agent="$HOME/Library/LaunchAgents/$label.plist"

usage() {
	echo "Usage: $0 install <config.toml> | pause | resume | uninstall" >&2
	exit 1
}

absolute() {
	case $1 in
	/*) printf '%s\n' "$1" ;;
	*) printf '%s/%s\n' "$PWD" "$1" ;;
	esac
}

xml() {
	printf '%s' "$1" | sed 's/&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g'
}

stop() {
	if launchctl print "$domain/$label" >/dev/null 2>&1; then
		launchctl bootout "$domain/$label"
	fi
}

case ${1-} in
install)
	[ "$#" = 2 ] && [ -f "$2" ] || usage
	if [ -e "$agent" ]; then
		echo 'Watch is installed. Use resume or uninstall first.' >&2
		exit 1
	fi
	client=$(command -v sjtu-pan-authd)
	rclone=$(command -v rclone)
	rclone=$(absolute "$rclone")
	umask 077
	mkdir -p "$(dirname "$agent")"
	temp=$(mktemp "$agent.XXXXXX")
	trap 'rm -f "$temp"' EXIT
	cat >"$temp" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>$label</string>
	<key>ProgramArguments</key>
	<array>
		<string>$(xml "$(absolute "$client")")</string>
		<string>watch</string>
		<string>--config</string>
		<string>$(xml "$(absolute "$2")")</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict><key>PATH</key><string>$(xml "${rclone%/*}"):/usr/bin:/bin:/usr/sbin:/sbin</string></dict>
	<key>RunAtLoad</key><true/>
</dict>
</plist>
EOF
	mv "$temp" "$agent"
	launchctl enable "$domain/$label"
	launchctl bootstrap "$domain" "$agent"
	;;
pause)
	[ -f "$agent" ] || usage
	launchctl disable "$domain/$label"
	stop
	;;
resume)
	[ -f "$agent" ] || usage
	launchctl enable "$domain/$label"
	launchctl bootstrap "$domain" "$agent"
	;;
uninstall)
	[ -f "$agent" ] || usage
	stop
	rm "$agent"
	;;
*) usage ;;
esac
