param(
  [ValidateSet('start', 'status', 'pull', 'stop')][string]$Action = 'status',
  [string]$DeviceId = '',
  [ValidateRange(10, 600)][int]$IntervalSeconds = 60,
  [int]$AppUserId = 100,
  [string]$OutputDir = ''
)

$ErrorActionPreference = 'Stop'
$projectRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
. (Join-Path $PSScriptRoot 'unplugged-collector-summary.ps1')
$devecoHome = @($env:DEVECO_STUDIO_HOME, $env:DEVECO_HOME,
  'C:\Program Files\Huawei\DevEco Studio') |
  Where-Object { $_ -and (Test-Path (Join-Path $_ 'product-info.json')) } | Select-Object -First 1
if (-not $devecoHome) { throw 'DevEco Studio was not found.' }
$hdc = Join-Path $devecoHome 'sdk\default\openharmony\toolchains\hdc.exe'
if (-not $DeviceId) {
  $targets = @(& $hdc list targets -v | Where-Object { $_ -match "`t`tUSB`tConnected`t" })
  if ($targets.Count -ne 1) { throw 'Specify DeviceId when exactly one USB device is not connected.' }
  $DeviceId = ($targets[0] -split "`t")[0]
}

$bundleName = 'io.github.tailscaleohos'
$remoteDir = '/data/local/tmp/mesharc-24h'
$filesDir = "/data/app/el2/$AppUserId/base/$bundleName/haps/entry/files"

function Write-Utf8Lf([string]$path, [string]$text) {
  $lf = ($text -replace "`r`n", "`n")
  if (-not $lf.EndsWith("`n")) { $lf += "`n" }
  [System.IO.File]::WriteAllText($path, $lf, (New-Object System.Text.UTF8Encoding($false)))
}

$probeOnceScript = @'
#!/bin/sh
# Single-shot read-only device probe for MeshArc unplugged telemetry (sed/grep/POSIX sh only).
FILES_DIR="__FILES_DIR__"
NOW_S=$(date +%s 2>/dev/null | sed 's/[^0-9]//g')
[ -z "$NOW_S" ] && NOW_S=0
NOW_MS="${NOW_S}000"

read_int() {
  if [ -r "$1" ]; then
    val=$(cat "$1" 2>/dev/null | sed 's/[^-0-9]//g')
  else
    val=""
  fi
  [ -n "$val" ] && printf '%s' "$val" || printf 'null'
}

read_kv_kb() {
  if [ -r "$1" ]; then
    val=$(grep -m1 "^$2:" "$1" 2>/dev/null | sed 's/[^0-9]//g')
  else
    val=""
  fi
  [ -n "$val" ] && printf '%s' "$val" || printf 'null'
}

PWR=$(hidumper -s 3301 -a -s 2>/dev/null | sed -n 's/.*Current State:[[:space:]]*//p' | sed -n '1p' | sed 's/[^A-Za-z0-9_]//g')
[ -z "$PWR" ] && PWR="unknown"

MEM_AVAIL=$(read_kv_kb /proc/meminfo MemAvailable)
SWAP_FREE=$(read_kv_kb /proc/meminfo SwapFree)

APP_FG="null"
CUR_B=""
AA_DUMP=$(aa dump -l 2>/dev/null | grep -E 'bundle name|state #')
if [ -n "$AA_DUMP" ]; then
  APP_FG="false"
  while IFS= read -r line; do
    case "$line" in
      *"bundle name ["*)
        CUR_B=${line#*bundle name [}
        CUR_B=${CUR_B%%]*}
        ;;
      *"state #FOREGROUND"*)
        if [ "$CUR_B" = "io.github.tailscaleohos" ]; then
          APP_FG="true"
          break
        fi
        ;;
    esac
  done <<EOF
$AA_DUMP
EOF
fi

set -- $(pidof io.github.tailscaleohos 2>/dev/null)
UP="$1"
case "$UP" in *[!0-9]*|"") UP="" ;; esac

set -- $(pidof io.github.tailscaleohos:vpn 2>/dev/null)
VP="$1"
case "$VP" in *[!0-9]*|"") VP="" ;; esac

UI_ADJ="null"; UI_SCORE="null"; UI_RSS="null"; UI_SWAP="null"
if [ -n "$UP" ] && [ -d "/proc/$UP" ]; then
  UI_ADJ=$(read_int "/proc/$UP/oom_score_adj")
  UI_SCORE=$(read_int "/proc/$UP/oom_score")
  UI_RSS=$(read_kv_kb "/proc/$UP/status" VmRSS)
  UI_SWAP=$(read_kv_kb "/proc/$UP/status" VmSwap)
else
  UP=""
fi

VPN_ADJ="null"; VPN_SCORE="null"; VPN_RSS="null"; VPN_SWAP="null"; VPN_ANON="null"
if [ -n "$VP" ] && [ -d "/proc/$VP" ]; then
  VPN_ADJ=$(read_int "/proc/$VP/oom_score_adj")
  VPN_SCORE=$(read_int "/proc/$VP/oom_score")
  VPN_RSS=$(read_kv_kb "/proc/$VP/status" VmRSS)
  VPN_SWAP=$(read_kv_kb "/proc/$VP/status" VmSwap)
  VPN_ANON=$(read_kv_kb "/proc/$VP/status" RssAnon)
else
  VP=""
fi

STATUS_LINE=""
if [ -r "$FILES_DIR/vpn-probe-status.txt" ]; then
  STATUS_LINE=$(cat "$FILES_DIR/vpn-probe-status.txt" 2>/dev/null)
fi

extract_field() {
  printf '%s' "$STATUS_LINE" | sed -n "s/.*[[:space:]|]*$1=\([^ |]*\).*/\1/p" | sed -n '1p' | sed 's/[^A-Za-z0-9_.-]//g'
}

VPN_STATE=$(extract_field state)
[ -z "$VPN_STATE" ] && VPN_STATE="unknown"
VPN_TUN=$(extract_field tun)
[ "$VPN_TUN" = "true" ] && TUN_JSON="true" || TUN_JSON="false"
HB_MS=$(extract_field heartbeatMs | sed 's/[^0-9]//g')
if [ -n "$HB_MS" ] && [ "$NOW_MS" -gt 0 ] 2>/dev/null; then
  HB_AGE=$((NOW_MS - HB_MS))
else
  HB_AGE="null"
fi
TX_BYTES=$(extract_field txBytes | sed 's/[^0-9]//g'); [ -z "$TX_BYTES" ] && TX_BYTES="null"
RX_BYTES=$(extract_field rxBytes | sed 's/[^0-9]//g'); [ -z "$RX_BYTES" ] && RX_BYTES="null"
TSESS=$(extract_field trafficSession | sed 's/[^0-9]//g'); [ -z "$TSESS" ] && TSESS="null"

printf '{"tsMs":%s,"power":"%s","memAvailKb":%s,"swapFreeKb":%s,"appFg":%s,"uiPid":"%s","uiAdj":%s,"uiScore":%s,"uiRssKb":%s,"uiSwapKb":%s,"vpnPid":"%s","vpnAdj":%s,"vpnScore":%s,"vpnRssKb":%s,"vpnSwapKb":%s,"vpnAnonKb":%s,"state":"%s","tun":%s,"hbAgeMs":%s,"txBytes":%s,"rxBytes":%s,"session":%s}\n' \
  "$NOW_MS" "$PWR" "$MEM_AVAIL" "$SWAP_FREE" "$APP_FG" \
  "$UP" "$UI_ADJ" "$UI_SCORE" "$UI_RSS" "$UI_SWAP" \
  "$VP" "$VPN_ADJ" "$VPN_SCORE" "$VPN_RSS" "$VPN_SWAP" "$VPN_ANON" \
  "$VPN_STATE" "$TUN_JSON" "$HB_AGE" "$TX_BYTES" "$RX_BYTES" "$TSESS"
'@.Replace('__FILES_DIR__', $filesDir)

$collectorScript = @'
#!/bin/sh
BASE_DIR="/data/local/tmp/mesharc-24h"
INTERVAL="$1"
[ -z "$INTERVAL" ] && INTERVAL=60
TOKEN="$2"
OUT_FILE="$BASE_DIR/samples.ndjson"
PREV_FILE="$BASE_DIR/samples.prev.ndjson"
PID_FILE="$BASE_DIR/collector.pid"
MAX_BYTES=20971520

printf '%s:%s\n' "$$" "$TOKEN" > "$PID_FILE"
trap 'rm -f "$PID_FILE"; exit 0' INT TERM

while true; do
  if [ -f "$OUT_FILE" ]; then
    SZ=$(wc -c < "$OUT_FILE" 2>/dev/null | sed 's/[^0-9]//g')
    if [ -n "$SZ" ] && [ "$SZ" -ge "$MAX_BYTES" ] 2>/dev/null; then
      mv -f "$OUT_FILE" "$PREV_FILE"
    fi
  fi
  /bin/sh "$BASE_DIR/probe-once.sh" >> "$OUT_FILE" 2>/dev/null
  sleep "$INTERVAL"
done
'@

function Invoke-Hdc([string[]]$hdcArgs) {
  $out = & $hdc -t $DeviceId @hdcArgs 2>&1
  if ($LASTEXITCODE -ne 0) {
    throw "hdc $($hdcArgs -join ' ') failed ($LASTEXITCODE): $($out -join "`n")"
  }
  return ($out -join "`n")
}

switch ($Action) {
  'start' {
    $tempDir = Join-Path ([System.IO.Path]::GetTempPath()) ('mesharc-collector-' + [System.Guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Force -Path $tempDir | Out-Null
    try {
      $localProbe = Join-Path $tempDir 'probe-once.sh'
      $localCollector = Join-Path $tempDir 'collector.sh'
      Write-Utf8Lf $localProbe $probeOnceScript
      Write-Utf8Lf $localCollector $collectorScript

      $startToken = [System.Guid]::NewGuid().ToString('N').Substring(0, 12)
      $killPrevious = New-CollectorKillShellSnippet -RemoteDir $remoteDir -EchoResult $false
      $null = Invoke-Hdc @('shell', "$killPrevious; rm -rf $remoteDir/samples.ndjson $remoteDir/samples.prev.ndjson $remoteDir/collector.pid; mkdir -p $remoteDir")
      $null = Invoke-Hdc @('file', 'send', $localProbe, "$remoteDir/probe-once.sh")
      $null = Invoke-Hdc @('file', 'send', $localCollector, "$remoteDir/collector.sh")
      $null = Invoke-Hdc @('shell', "chmod 755 $remoteDir/probe-once.sh $remoteDir/collector.sh")

      # Launch detached with setsid so it survives USB unplug (hdcd stop).
      $null = Invoke-Hdc @('shell', "setsid /bin/sh $remoteDir/collector.sh $IntervalSeconds $startToken </dev/null >/dev/null 2>&1 &")
      Start-Sleep -Seconds 3
      $verify = Invoke-Hdc @('shell', "RAW=`$(cat $remoteDir/collector.pid 2>/dev/null); COL_PID=`$(printf '%s' `"`$RAW`" | sed -n 's/^\([0-9][0-9]*\).*/\1/p'); echo PID=`$COL_PID; ps -o pid,ppid,stat,args -p `$COL_PID 2>/dev/null; echo LINES=`$(wc -l < $remoteDir/samples.ndjson 2>/dev/null); head -n 1 $remoteDir/samples.ndjson 2>/dev/null")
      Write-Host $verify
      if ($verify -notmatch 'PID=\d+' -or $verify -notmatch '"tsMs":\d+') {
        throw "Collector failed startup smoke verification: $verify"
      }
      Write-Host "Detached resident collector started (interval=${IntervalSeconds}s). App RuntimeDiagnosticService also records independently across unplug/reboot."
    } finally {
      Remove-Item -Recurse -Force -ErrorAction SilentlyContinue $tempDir
    }
  }

  'status' {
    $st = Invoke-Hdc @('shell', "RAW=`$(cat $remoteDir/collector.pid 2>/dev/null); COL_PID=`$(printf '%s' `"`$RAW`" | sed -n 's/^\([0-9][0-9]*\).*/\1/p'); echo COL_PID=`$COL_PID; if [ -n `"`$COL_PID`" ]; then ps -o pid,ppid,stat,etime,args -p `$COL_PID 2>/dev/null || echo NOT_RUNNING; else echo NOT_RUNNING; fi; echo SAMPLE_LINES=`$(wc -l < $remoteDir/samples.ndjson 2>/dev/null); echo LAST_SAMPLE=; tail -n 1 $remoteDir/samples.ndjson 2>/dev/null")
    Write-Host $st
  }

  'stop' {
    $stopSnippet = New-CollectorKillShellSnippet -RemoteDir $remoteDir -EchoResult $true
    $res = Invoke-Hdc @('shell', $stopSnippet)
    Write-Host $res
  }

  'pull' {
    if (-not $OutputDir) {
      $OutputDir = Join-Path $projectRoot ('.codex/unplugged-24h/' + (Get-Date -Format 'yyyyMMdd-HHmmss'))
    }
    New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null

    foreach ($remoteFile in @('samples.ndjson', 'samples.prev.ndjson')) {
      $exists = (& $hdc -t $DeviceId shell "[ -f $remoteDir/$remoteFile ] && echo YES || echo NO") -join ''
      if ($exists.Trim() -eq 'YES') {
        $null = Invoke-Hdc @('file', 'recv', "$remoteDir/$remoteFile", (Join-Path $OutputDir $remoteFile))
      }
    }

    # Pull Layer 1 app-internal rolling diagnostics safely via bundle sandbox access.
    $appFiles = @(
      'runtime-ui-0.ndjson', 'runtime-ui-1.ndjson', 'runtime-ui-2.ndjson', 'runtime-ui-3.ndjson',
      'runtime-vpn-0.ndjson', 'runtime-vpn-1.ndjson', 'runtime-vpn-2.ndjson', 'runtime-vpn-3.ndjson',
      'diagnostic-ui-events.ndjson', 'diagnostic-vpn-events.ndjson', 'vpn-probe-status.txt'
    )
    $appOutDir = Join-Path $OutputDir 'app-diagnostics'
    New-Item -ItemType Directory -Force -Path $appOutDir | Out-Null
    foreach ($f in $appFiles) {
      $exists = (& $hdc -t $DeviceId shell -b $bundleName "[ -f $filesDir/$f ] && echo YES || echo NO" 2>$null) -join ''
      if ($exists.Trim() -eq 'YES') {
        $content = & $hdc -t $DeviceId shell -b $bundleName cat "$filesDir/$f" 2>$null
        if ($LASTEXITCODE -eq 0 -and $content) {
          ($content -join "`n") + "`n" | Set-Content -Encoding UTF8 (Join-Path $appOutDir $f)
        }
      }
    }

    # Parse and summarize combined evidence
    $sampleFiles = @(Join-Path $OutputDir 'samples.prev.ndjson'; Join-Path $OutputDir 'samples.ndjson') | Where-Object { Test-Path $_ }
    $summary = New-MeshArcUnpluggedSummary -SampleFiles $sampleFiles -AppOutDir $appOutDir -OutputDir $OutputDir
    ($summary | ConvertTo-Json -Depth 4) | Set-Content -Encoding UTF8 (Join-Path $OutputDir 'summary.json')

    $reportLines = @(
      '# MeshArc Unplugged Telemetry Report',
      "- Pulled at: $($summary.pulledAt)",
      "- Layer 2 Shell Samples: $($summary.shellSampleCount) (span: $($summary.shellSpanSeconds)s)",
      "- Unique UI PIDs: $($summary.uniqueUiPids -join ', ')",
      "- Unique VPN PIDs: $($summary.uniqueVpnPids -join ', ')",
      "- VPN oom_score_adj range: $($summary.vpnAdjRange.min) .. $($summary.vpnAdjRange.max)",
      "- UI oom_score_adj range: $($summary.uiAdjRange.min) .. $($summary.uiAdjRange.max)",
      "- VPN VmRSS range (KB): $($summary.vpnRssKbRange.min) .. $($summary.vpnRssKbRange.max)",
      "- System Min MemAvailable (KB): $($summary.minMemAvailKb)",
      "- Tunnel Running & TUN active (live PID + fresh HB): $($summary.tunnelRunningRatio) (missing status: $($summary.statusMissingSamples), stale status: $($summary.staleStatusSamples))",
      "- Layer 1 App Runtime Events: $($summary.appRuntimeEventCount) (window: $($summary.windowRuntimeEventCount)), APP_KILLED: $($summary.appKillEvents), APP_CRASH: $($summary.appCrashEvents), APP_FREEZE: $($summary.appFreezeEvents), LMK/ResourceKills: $($summary.windowLowMemoryOrResourceKills)",
      "- Battery SOC: $($summary.batterySocFirst)% -> $($summary.batterySocLast)%",
      "- App-recorded VPN oom_score_adj values: $($summary.appRecordedVpnAdjValues -join ', ')"
    )
    $reportLines -join "`n" | Set-Content -Encoding UTF8 (Join-Path $OutputDir 'report.md')
    Write-Host ($summary | ConvertTo-Json -Depth 4)
  }
}
