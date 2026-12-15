#!/bin/bash
# End to end with the Android agent: an emulator running (adb sees it), the fork's
# debug APK built, the onboarding done once. Reinstalls the app, resets its remote
# state, starts the Go e2e test (internal/app/android_test.go) and pairs through
# the app's UI; results in $W/e2e.log. Needs Go.
#   APK=…/app-debug.apk [RELAY_URL=ws://10.0.2.2:…/adm/relay RELAY_TOKEN=…] tests/android/run.sh
T=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$T/../.." && pwd)
W=${E2E_DIR:-/tmp/adm-android-e2e}; export E2E_DIR=$W
A=${ADB:-$HOME/Android/Sdk/platform-tools/adb}; P=com.abdownloadmanager.debug
APK=${APK:-$T/../../../AB-Download-Manager-Actions/android/app/build/outputs/apk/debug/app-debug.apk}
pkill -f "[a]pp.test.*TestAndroid"; sleep 1
export ADB=$A
(cd "$ROOT" && go build -o "$W.ui" ./tools/android-ui) || exit 1
UI=$W.ui
$A install -r -g "$APK" | tail -1
$A shell am force-stop $P
rm -rf $W; mkdir -p $W
cd "$ROOT" && nohup go test -tags android_e2e -run TestAndroid -count=1 -v -timeout 90m ./internal/app/ > $W/e2e.log 2>&1 &
until [ -f $W/ready.flag ]; do sleep 1; done
R=$(cat $W/relay_phone.txt)
echo "{\"settings\":{\"enabled\":true,\"relay\":\"$R\",\"token\":\"${RELAY_TOKEN:-}\",\"lanAddress\":\"127.0.0.1:17339\",\"name\":\"Emulator\"}}" > $W/state.json
$A push $W/state.json /data/local/tmp/state.json >/dev/null
$A shell "run-as $P cp /data/local/tmp/state.json files/remote/state.json"
$A forward tcp:17339 tcp:7339 >/dev/null
$A shell input keyevent KEYCODE_WAKEUP
# A system dialog left from booting (an ANR of a system app) would cover the app.
$A shell am broadcast -a android.intent.action.CLOSE_SYSTEM_DIALOGS >/dev/null 2>&1
timeout 8 $UI tap Wait >/dev/null 2>&1
$A shell monkey -p $P -c android.intent.category.LAUNCHER 1 >/dev/null 2>&1
sleep 5
# A first start on a software-drawn emulator can be slow enough for Android's
# "isn't responding" dialog, over the app or system: dismissed until Settings opens.
for i in $(seq 1 10); do
  timeout 8 $UI tap Wait >/dev/null 2>&1
  timeout 30 $UI tap Menu >/dev/null && sleep 1 && timeout 30 $UI tap Settings >/dev/null && sleep 2 && break
  sleep 5
done
for i in $(seq 1 24); do
  timeout 8 $UI tap Wait >/dev/null 2>&1
  [ "$(timeout 30 $UI text Computers)" = Computers ] && break
  if [ $i -le 12 ]; then $A shell input swipe 540 1500 540 1100 400; else $A shell input swipe 540 1100 540 1500 400; fi
done
timeout 60 $UI tap Computers && sleep 3
timeout 60 $UI tap "Show pairing link"; sleep 2
timeout 30 $UI text "adm-pair:*" > $W/link.txt
cat $W/link.txt
timeout 120 $UI wait "Pair with*" && timeout 30 $UI tap Accept
until grep -q "passed," $W/e2e.log || ! pgrep -f "[a]pp.test.*TestAndroid" >/dev/null; do sleep 3; done
grep -E "PASS|FAIL|passed" $W/e2e.log
