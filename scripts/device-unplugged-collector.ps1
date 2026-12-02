param(
  [ValidateSet('start', 'status', 'pull', 'stop')][string]$Action = 'status',
  [string]$DeviceId = '',
  [ValidateRange(10, 600)][int]$IntervalSeconds = 60,
  [int]$AppUserId = 100,
  [string]$OutputDir = ''
)

$ErrorActionPreference = 'Stop'
$projectRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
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

FG=""
CUR_B=""
AA_DUMP=$(aa dump -l 2>/dev/null | grep -E 'bundle name|state #')
if [ -n "$AA_DUMP" ]; then
  while IFS= read -r line; do
    case "$line" in
      *"bundle name ["*)
        CUR_B=${line#*bundle name [}
        CUR_B=${CUR_B%%]*}
        ;;
      *"state #FOREGROUND"*)
        if [ -n "$CUR_B" ]; then
          case ",$FG," in
            *",$CUR_B,"*) ;;
            *) FG="${FG:+$FG,}$CUR_B" ;;
          esac
        fi
        ;;
    esac
  done <<EOF
$AA_DUMP
EOF
fi
FG=$(printf '%s' "$FG" | sed 's/[^A-Za-z0-9._,:-]//g')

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

printf '{"tsMs":%s,"power":"%s","memAvailKb":%s,"swapFreeKb":%s,"fg":"%s","uiPid":"%s","uiAdj":%s,"uiScore":%s,"uiRssKb":%s,"uiSwapKb":%s,"vpnPid":"%s","vpnAdj":%s,"vpnScore":%s,"vpnRssKb":%s,"vpnSwapKb":%s,"vpnAnonKb":%s,"state":"%s","tun":%s,"hbAgeMs":%s,"txBytes":%s,"rxBytes":%s,"session":%s}\n' \
  "$NOW_MS" "$PWR" "$MEM_AVAIL" "$SWAP_FREE" "$FG" \
  "$UP" "$UI_ADJ" "$UI_SCORE" "$UI_RSS" "$UI_SWAP" \
  "$VP" "$VPN_ADJ" "$VPN_SCORE" "$VPN_RSS" "$VPN_SWAP" "$VPN_ANON" \
  "$VPN_STATE" "$TUN_JSON" "$HB_AGE" "$TX_BYTES" "$RX_BYTES" "$TSESS"
'@.Replace('__FILES_DIR__', $filesDir)

$collectorScript = @'
#!/bin/sh
BASE_DIR="/data/local/tmp/mesharc-24h"
INTERVAL="$1"
[ -z "$INTERVAL" ] && INTERVAL=60
OUT_FILE="$BASE_DIR/samples.ndjson"
PREV_FILE="$BASE_DIR/samples.prev.ndjson"
PID_FILE="$BASE_DIR/collector.pid"
MAX_BYTES=20971520

echo $$ > "$PID_FILE"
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

      $null = Invoke-Hdc @('shell', "if [ -r $remoteDir/collector.pid ]; then P=`$(cat $remoteDir/collector.pid 2>/dev/null | sed 's/[^0-9]//g'); [ -n `"`$P`" ] && kill `$P 2>/dev/null; fi; rm -rf $remoteDir/samples.ndjson $remoteDir/samples.prev.ndjson $remoteDir/collector.pid; mkdir -p $remoteDir")
      $null = Invoke-Hdc @('file', 'send', $localProbe, "$remoteDir/probe-once.sh")
      $null = Invoke-Hdc @('file', 'send', $localCollector, "$remoteDir/collector.sh")
      $null = Invoke-Hdc @('shell', "chmod 755 $remoteDir/probe-once.sh $remoteDir/collector.sh")

      # Launch detached with setsid so it survives USB unplug (hdcd stop).
      $null = Invoke-Hdc @('shell', "setsid /bin/sh $remoteDir/collector.sh $IntervalSeconds </dev/null >/dev/null 2>&1 &")
      Start-Sleep -Seconds 3
      $verify = Invoke-Hdc @('shell', "COL_PID=`$(cat $remoteDir/collector.pid 2>/dev/null | sed 's/[^0-9]//g'); echo PID=`$COL_PID; ps -o pid,ppid,stat,args -p `$COL_PID 2>/dev/null; echo LINES=`$(wc -l < $remoteDir/samples.ndjson 2>/dev/null); head -n 1 $remoteDir/samples.ndjson 2>/dev/null")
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
    $st = Invoke-Hdc @('shell', "COL_PID=`$(cat $remoteDir/collector.pid 2>/dev/null | sed 's/[^0-9]//g'); echo COL_PID=`$COL_PID; if [ -n `"`$COL_PID`" ]; then ps -o pid,ppid,stat,etime,args -p `$COL_PID 2>/dev/null || echo NOT_RUNNING; else echo NOT_RUNNING; fi; echo SAMPLE_LINES=`$(wc -l < $remoteDir/samples.ndjson 2>/dev/null); echo LAST_SAMPLE=; tail -n 1 $remoteDir/samples.ndjson 2>/dev/null")
    Write-Host $st
  }

  'stop' {
    $res = Invoke-Hdc @('shell', "if [ -r $remoteDir/collector.pid ]; then P=`$(cat $remoteDir/collector.pid 2>/dev/null | sed 's/[^0-9]//g'); [ -n `"`$P`" ] && kill `$P 2>/dev/null && echo KILLED=`$P; rm -f $remoteDir/collector.pid; else echo NO_PID_FILE; fi")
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
    $rows = @()
    foreach ($sf in $sampleFiles) {
      foreach ($line in (Get-Content $sf -Encoding UTF8)) {
        if ($line.Trim().StartsWith('{')) {
          try { $rows += ($line | ConvertFrom-Json) } catch {}
        }
      }
    }

    $rtFiles = @(Get-ChildItem $appOutDir -Filter 'runtime-*.ndjson' -ErrorAction SilentlyContinue)
    $rtEvents = @()
    foreach ($rf in $rtFiles) {
      foreach ($line in (Get-Content $rf.FullName -Encoding UTF8)) {
        if ($line.Trim().StartsWith('{')) {
          try { $rtEvents += ($line | ConvertFrom-Json) } catch {}
        }
      }
    }
    $winStartMs = if ($rows.Count -ge 1) { [long]$rows[0].tsMs - 60000 } else { 0L }
    $winEndMs = if ($rows.Count -ge 1) { [long]$rows[-1].tsMs + 60000 } else { [long]::MaxValue }
    $winEvents = @($rtEvents | Where-Object { $null -ne $_.timestampMs -and [long]$_.timestampMs -ge $winStartMs -and [long]$_.timestampMs -le $winEndMs })
    $kills = @($winEvents | Where-Object { $_.event -eq 'system_APP_KILLED' -or $_.event -like 'kill_reason_*' })
    $lmkOrResourceKills = @($winEvents | Where-Object { $_.event -eq 'kill_reason_LowMemoryKill' -or ($_.event -eq 'previous_exit_reason' -and [int]$_.code -eq 7) })
    $batteryRows = @($winEvents | Where-Object { $_.event -eq 'battery_soc' -and $_.code -ge 0 -and $_.code -le 100 })
    $rtAdjs = @($winEvents | Where-Object { $_.source -eq 'vpn' -and $_.event -eq 'oom_score_adj' })

    $uiPids = @($rows | Where-Object { $_.uiPid } | ForEach-Object { $_.uiPid } | Select-Object -Unique)
    $vpnPids = @($rows | Where-Object { $_.vpnPid } | ForEach-Object { $_.vpnPid } | Select-Object -Unique)
    $vpnAdjs = @($rows | Where-Object { $null -ne $_.vpnAdj } | ForEach-Object { [int]$_.vpnAdj })
    $uiAdjs = @($rows | Where-Object { $null -ne $_.uiAdj } | ForEach-Object { [int]$_.uiAdj })
    $vpnRss = @($rows | Where-Object { $null -ne $_.vpnRssKb } | ForEach-Object { [int]$_.vpnRssKb })
    $memAvail = @($rows | Where-Object { $null -ne $_.memAvailKb } | ForEach-Object { [int]$_.memAvailKb })
    $tunUp = @($rows | Where-Object { $_.state -eq 'Running' -and $_.tun -eq $true }).Count

    $spanSec = if ($rows.Count -ge 2) { [int][math]::Round(($rows[-1].tsMs - $rows[0].tsMs) / 1000.0) } else { 0 }
    $summary = [ordered]@{
      pulledAt = (Get-Date -Format 'o')
      shellSampleCount = $rows.Count
      shellSpanSeconds = $spanSec
      uniqueUiPids = $uiPids
      uniqueVpnPids = $vpnPids
      uiAdjRange = if ($uiAdjs.Count) { [ordered]@{ min = ($uiAdjs | Measure-Object -Minimum).Minimum; max = ($uiAdjs | Measure-Object -Maximum).Maximum } } else { $null }
      vpnAdjRange = if ($vpnAdjs.Count) { [ordered]@{ min = ($vpnAdjs | Measure-Object -Minimum).Minimum; max = ($vpnAdjs | Measure-Object -Maximum).Maximum } } else { $null }
      vpnRssKbRange = if ($vpnRss.Count) { [ordered]@{ min = ($vpnRss | Measure-Object -Minimum).Minimum; max = ($vpnRss | Measure-Object -Maximum).Maximum } } else { $null }
      minMemAvailKb = if ($memAvail.Count) { ($memAvail | Measure-Object -Minimum).Minimum } else { $null }
      tunnelRunningRatio = if ($rows.Count -gt 0) { "$tunUp/$($rows.Count) ($([math]::Round($tunUp * 100.0 / $rows.Count, 1))%)" } else { '0/0' }
      appRuntimeEventCount = $rtEvents.Count
      windowRuntimeEventCount = $winEvents.Count
      appKillEvents = $kills.Count
      windowLowMemoryOrResourceKills = $lmkOrResourceKills.Count
      batterySocFirst = if ($batteryRows.Count) { $batteryRows[0].code } else { $null }
      batterySocLast = if ($batteryRows.Count) { $batteryRows[-1].code } else { $null }
      appRecordedVpnAdjValues = @($rtAdjs | ForEach-Object { $_.code } | Select-Object -Unique)
      outputDir = $OutputDir
    }
    ($summary | ConvertTo-Json -Depth 4) | Set-Content -Encoding UTF8 (Join-Path $OutputDir 'summary.json')

    $reportLines = @(
      '# MeshArc Unplugged Telemetry Report',
      "- Pulled at: $($summary.pulledAt)",
      "- Layer 2 Shell Samples: $($summary.shellSampleCount) (span: $($summary.shellSpanSeconds)s)",
      "- Unique UI PIDs: $($uiPids -join ', ')",
      "- Unique VPN PIDs: $($vpnPids -join ', ')",
      "- VPN oom_score_adj range: $($summary.vpnAdjRange.min) .. $($summary.vpnAdjRange.max)",
      "- UI oom_score_adj range: $($summary.uiAdjRange.min) .. $($summary.uiAdjRange.max)",
      "- VPN VmRSS range (KB): $($summary.vpnRssKbRange.min) .. $($summary.vpnRssKbRange.max)",
      "- System Min MemAvailable (KB): $($summary.minMemAvailKb)",
      "- Tunnel Running & TUN active: $($summary.tunnelRunningRatio)",
      "- Layer 1 App Runtime Events: $($summary.appRuntimeEventCount) (window: $($summary.windowRuntimeEventCount)), APP_KILLED events: $($summary.appKillEvents), LMK/ResourceKills: $($summary.windowLowMemoryOrResourceKills)",
      "- Battery SOC: $($summary.batterySocFirst)% -> $($summary.batterySocLast)%",
      "- App-recorded VPN oom_score_adj values: $($summary.appRecordedVpnAdjValues -join ', ')"
    )
    $reportLines -join "`n" | Set-Content -Encoding UTF8 (Join-Path $OutputDir 'report.md')
    Write-Host ($summary | ConvertTo-Json -Depth 4)
  }
}
