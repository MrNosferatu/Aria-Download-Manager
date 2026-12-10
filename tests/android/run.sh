#!/bin/bash
# End to end with the Android agent: an emulator running (adb sees it), the fork's
# debug APK built, the onboarding done once. Reinstalls the app, resets its remote
# state, starts e2e.py and pairs through the app's UI; results in $W/e2e.log.
#   APK=…/app-debug.apk [RELAY_URL=ws://10.0.2.2:…/adm/relay RELAY_TOKEN=…] tests/android/run.sh
T=$(cd "$(dirname "$0")" && pwd)
W=${E2E_DIR:-/tmp/adm-android-e2e}; export E2E_DIR=$W
A=${ADB:-$HOME/Android/Sdk/platform-tools/adb}; P=com.abdownloadmanager.debug
PY=${PYTHON:-python3}
APK=${APK:-$T/../../../AB-Download-Manager-Actions/android/app/build/outputs/apk/debug/app-debug.apk}
pkill -f "[e]2e.py --android"; sleep 1
$A install -r -g "$APK" | tail -1
$A shell am force-stop $P
rm -rf $W; mkdir -p $W
nohup $PY -u $T/e2e.py --android > $W/e2e.log 2>&1 &
until [ -f $W/ready.flag ]; do sleep 1; done
R=$(cat $W/relay_phone.txt)
echo "{\"settings\":{\"enabled\":true,\"relay\":\"$R\",\"token\":\"${RELAY_TOKEN:-}\",\"lanAddress\":\"127.0.0.1:17339\",\"name\":\"Emulator\"}}" > $W/state.json
$A push $W/state.json /data/local/tmp/state.json >/dev/null
$A shell "run-as $P cp /data/local/tmp/state.json files/remote/state.json"
$A forward tcp:17339 tcp:7339 >/dev/null
$A shell input keyevent KEYCODE_WAKEUP
# A system dialog left from booting (an ANR of a system app) would cover the app.
$A shell am broadcast -a android.intent.action.CLOSE_SYSTEM_DIALOGS >/dev/null 2>&1
timeout 8 $T/ui.py tap Wait >/dev/null 2>&1
$A shell monkey -p $P -c android.intent.category.LAUNCHER 1 >/dev/null 2>&1
sleep 5
# A first start on a software-drawn emulator can be slow enough for Android's
# "isn't responding" dialog, over the app or system: dismissed until Settings opens.
for i in $(seq 1 10); do
  timeout 8 $T/ui.py tap Wait >/dev/null 2>&1
  timeout 30 $T/ui.py tap Menu >/dev/null && sleep 1 && timeout 30 $T/ui.py tap Settings >/dev/null && sleep 2 && break
  sleep 5
done
for i in $(seq 1 24); do
  timeout 8 $T/ui.py tap Wait >/dev/null 2>&1
  [ "$(timeout 30 $T/ui.py text Computers)" = Computers ] && break
  if [ $i -le 12 ]; then $A shell input swipe 540 1500 540 1100 400; else $A shell input swipe 540 1100 540 1500 400; fi
done
timeout 60 $T/ui.py tap Computers && sleep 3
timeout 60 $T/ui.py tap "Show pairing link"; sleep 2
timeout 30 $T/ui.py text "adm-pair:*" > $W/link.txt
cat $W/link.txt
timeout 120 $T/ui.py wait "Pair with*" && timeout 30 $T/ui.py tap Accept
until grep -q "passed," $W/e2e.log || ! pgrep -f "[e]2e.py --android" >/dev/null; do sleep 3; done
grep -E "PASS|FAIL|passed" $W/e2e.log
