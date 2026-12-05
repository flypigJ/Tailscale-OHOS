#requires -Version 5.1

function New-CollectorKillShellSnippet {
  param(
    [Parameter(Mandatory)][string]$RemoteDir,
    [bool]$EchoResult = $false
  )
  $pidFile = "$RemoteDir/collector.pid"
  $collectorPath = "$RemoteDir/collector.sh"
  $matchBody = "RAW=`$(cat $pidFile 2>/dev/null); P=`$(printf '%s' `"`$RAW`" | sed -n 's/^\([0-9][0-9]*\).*/\1/p'); TOK=`$(printf '%s' `"`$RAW`" | sed -n 's/^[0-9][0-9]*:\([A-Za-z0-9_-][A-Za-z0-9_-]*\).*/\1/p'); if [ -n `"`$P`" ]; then CMD=`$(ps -o pid,args -p `$P 2>/dev/null); MATCH=0; case `"`$CMD`" in *`"$collectorPath`"*) if [ -z `"`$TOK`" ]; then MATCH=1; else case `"`$CMD`" in *`"`$TOK`"*) MATCH=1 ;; esac; fi ;; esac; "
  if ($EchoResult) {
    return "if [ -r $pidFile ]; then ${matchBody}if [ `"`$MATCH`" -eq 1 ]; then kill `$P 2>/dev/null && echo KILLED=`$P; else echo SKIPPED_FOREIGN_PID=`$P; fi; fi; rm -f $pidFile; else echo NO_PID_FILE; fi"
  }
  return "if [ -r $pidFile ]; then ${matchBody}if [ `"`$MATCH`" -eq 1 ]; then kill `$P 2>/dev/null; fi; fi; rm -f $pidFile; fi"
}

function New-MeshArcUnpluggedSummary {
  param(
    [string[]]$SampleFiles = @(),
    [string]$AppOutDir = '',
    [string]$OutputDir = ''
  )

  $rows = @()
  foreach ($sf in $SampleFiles) {
    if ($sf -and (Test-Path -LiteralPath $sf)) {
      foreach ($line in (Get-Content -LiteralPath $sf -Encoding UTF8)) {
        if ($line.Trim().StartsWith('{')) {
          try { $rows += ($line | ConvertFrom-Json) } catch {}
        }
      }
    }
  }
  $rows = @($rows | Sort-Object { [long]$_.tsMs })

  $orderedRtFiles = @()
  if ($AppOutDir -and (Test-Path -LiteralPath $AppOutDir)) {
    foreach ($owner in @('ui', 'vpn')) {
      for ($idx = 3; $idx -ge 0; $idx--) {
        $candidate = Join-Path $AppOutDir "runtime-$owner-$idx.ndjson"
        if (Test-Path -LiteralPath $candidate) {
          $orderedRtFiles += (Get-Item -LiteralPath $candidate)
        }
      }
    }
    $knownPaths = @($orderedRtFiles | ForEach-Object { $_.FullName })
    $extraRtFiles = @(Get-ChildItem -LiteralPath $AppOutDir -Filter 'runtime-*.ndjson' -ErrorAction SilentlyContinue |
      Where-Object { $knownPaths -notcontains $_.FullName } | Sort-Object Name)
    $orderedRtFiles += $extraRtFiles
  }

  $rtRecords = @()
  $readOrder = 0
  foreach ($rf in $orderedRtFiles) {
    foreach ($line in (Get-Content -LiteralPath $rf.FullName -Encoding UTF8)) {
      if ($line.Trim().StartsWith('{')) {
        try {
          $obj = $line | ConvertFrom-Json
          $rtRecords += [pscustomobject]@{
            Event = $obj
            ReadOrder = $readOrder
            FileName = $rf.Name
          }
          $readOrder++
        } catch {}
      }
    }
  }

  $winStartMs = if ($rows.Count -ge 1) { [long]$rows[0].tsMs - 60000 } else { 0L }
  $winEndMs = if ($rows.Count -ge 1) { [long]$rows[-1].tsMs + 60000 } else { [long]::MaxValue }
  $inWindowRecords = @($rtRecords | Where-Object {
    $null -ne $_.Event.timestampMs -and [long]$_.Event.timestampMs -ge $winStartMs -and [long]$_.Event.timestampMs -le $winEndMs
  })
  $sortedWinRecords = @($inWindowRecords | Sort-Object { [long]$_.Event.timestampMs }, { $_.ReadOrder })
  $winEvents = @($sortedWinRecords | ForEach-Object { $_.Event })

  $appKillEvents = @($winEvents | Where-Object { $_.event -eq 'system_APP_KILLED' }).Count
  $appCrashEvents = @($winEvents | Where-Object { $_.event -eq 'system_APP_CRASH' }).Count
  $appFreezeEvents = @($winEvents | Where-Object { $_.event -eq 'system_APP_FREEZE' }).Count

  $countedKillPids = @{}
  $lmkOrResourceKillCount = 0
  $recordsByFile = @{}
  foreach ($rec in $inWindowRecords) {
    if (-not $recordsByFile.ContainsKey($rec.FileName)) {
      $recordsByFile[$rec.FileName] = New-Object System.Collections.ArrayList
    }
    [void]$recordsByFile[$rec.FileName].Add($rec.Event)
  }

  $startupBlocks = @()
  foreach ($fileName in $recordsByFile.Keys) {
    $fileEvents = @($recordsByFile[$fileName])
    $batches = @()
    $currentBatch = @()
    foreach ($ev in $fileEvents) {
      $startsNewBatch = ($ev.event -eq 'runtime_process_pid') -or
        ($currentBatch.Count -gt 0 -and ($ev.event -eq 'system_APP_KILLED' -or $ev.event -eq 'system_APP_CRASH' -or $ev.event -eq 'system_APP_FREEZE') -and
          -not ($currentBatch | Where-Object { $_.event -eq 'runtime_process_pid' }))
      if ($startsNewBatch -and $currentBatch.Count -gt 0) {
        $batches += ,$currentBatch
        $currentBatch = @()
      }
      $currentBatch += $ev
    }
    if ($currentBatch.Count -gt 0) {
      $batches += ,$currentBatch
    }

    foreach ($batch in $batches) {
      $primary = $batch | Where-Object {
        $_.event -eq 'system_APP_KILLED' -or $_.event -eq 'system_APP_CRASH' -or $_.event -eq 'system_APP_FREEZE'
      } | Select-Object -First 1
      if ($null -ne $primary -and $primary.event -eq 'system_APP_KILLED') {
        $isLmk = $null -ne ($batch | Where-Object {
          $_.event -match '^kill_reason_(LowMemoryKill|SwapFull|OomKiller|RssThresholdKiller|ResourceLeak.*)$'
        } | Select-Object -First 1)
        if ($isLmk) {
          $lmkOrResourceKillCount++
          $exitPidRow = $batch | Where-Object { $_.event -eq 'system_exit_pid' -and [long]$_.code -gt 0 } | Select-Object -First 1
          if ($null -ne $exitPidRow) {
            $countedKillPids[[long]$exitPidRow.code] = $true
          }
        }
      }
    }

    $currentStartup = @{ hasLmk = $false; exitPid = 0L }
    foreach ($ev in $fileEvents) {
      if ($ev.event -eq 'session_started') {
        if ($currentStartup.hasLmk) {
          $startupBlocks += [pscustomobject]$currentStartup
        }
        $currentStartup = @{ hasLmk = $false; exitPid = 0L }
      } elseif ($ev.event -eq 'previous_exit_reason' -and [int]$ev.code -eq 7) {
        if ($currentStartup.hasLmk) {
          $startupBlocks += [pscustomobject]$currentStartup
          $currentStartup = @{ hasLmk = $false; exitPid = 0L }
        }
        $currentStartup.hasLmk = $true
      } elseif ($ev.event -eq 'previous_exit_pid' -and [long]$ev.code -gt 0) {
        $currentStartup.exitPid = [long]$ev.code
      }
    }
    if ($currentStartup.hasLmk) {
      $startupBlocks += [pscustomobject]$currentStartup
    }
  }

  foreach ($sb in $startupBlocks) {
    if ($sb.exitPid -gt 0) {
      if (-not $countedKillPids.ContainsKey($sb.exitPid)) {
        $lmkOrResourceKillCount++
        $countedKillPids[$sb.exitPid] = $true
      }
    } elseif ($appKillEvents -eq 0) {
      $lmkOrResourceKillCount++
    }
  }

  $batteryRows = @($winEvents | Where-Object { $_.event -eq 'battery_soc' -and $_.code -ge 0 -and $_.code -le 100 })
  $rtAdjs = @($winEvents | Where-Object { $_.source -eq 'vpn' -and $_.event -eq 'oom_score_adj' })

  $uiPids = @($rows | Where-Object { $_.uiPid } | ForEach-Object { $_.uiPid } | Select-Object -Unique)
  $vpnPids = @($rows | Where-Object { $_.vpnPid } | ForEach-Object { $_.vpnPid } | Select-Object -Unique)
  $vpnAdjs = @($rows | Where-Object { $null -ne $_.vpnAdj } | ForEach-Object { [int]$_.vpnAdj })
  $uiAdjs = @($rows | Where-Object { $null -ne $_.uiAdj } | ForEach-Object { [int]$_.uiAdj })
  $vpnRss = @($rows | Where-Object { $null -ne $_.vpnRssKb } | ForEach-Object { [int]$_.vpnRssKb })
  $memAvail = @($rows | Where-Object { $null -ne $_.memAvailKb } | ForEach-Object { [int]$_.memAvailKb })

  $vpnProcessAliveSamples = @($rows | Where-Object { $_.vpnPid -match '^\d+$' }).Count
  $tunUp = @($rows | Where-Object {
    $_.vpnPid -match '^\d+$' -and
    $_.state -eq 'Running' -and
    $_.tun -eq $true -and
    $null -ne $_.hbAgeMs -and
    [long]$_.hbAgeMs -ge -2000 -and
    [long]$_.hbAgeMs -le 15000
  }).Count
  $statusMissingSamples = @($rows | Where-Object { $_.state -eq 'unknown' -or $null -eq $_.hbAgeMs }).Count
  $livePidStatusMissing = @($rows | Where-Object {
    $_.vpnPid -match '^\d+$' -and ($_.state -eq 'unknown' -or $null -eq $_.hbAgeMs)
  }).Count
  $staleStatusSamples = @($rows | Where-Object {
    $_.state -eq 'Running' -and
    $_.tun -eq $true -and
    -not (
      $_.vpnPid -match '^\d+$' -and
      $null -ne $_.hbAgeMs -and
      [long]$_.hbAgeMs -ge -2000 -and
      [long]$_.hbAgeMs -le 15000
    )
  }).Count
  $evaluableCount = [math]::Max(0, $rows.Count - $livePidStatusMissing)

  $spanSec = if ($rows.Count -ge 2) { [int][math]::Round(($rows[-1].tsMs - $rows[0].tsMs) / 1000.0) } else { 0 }
  return [ordered]@{
    pulledAt = (Get-Date -Format 'o')
    shellSampleCount = $rows.Count
    shellSpanSeconds = $spanSec
    uniqueUiPids = $uiPids
    uniqueVpnPids = $vpnPids
    uiAdjRange = if ($uiAdjs.Count) { [ordered]@{ min = ($uiAdjs | Measure-Object -Minimum).Minimum; max = ($uiAdjs | Measure-Object -Maximum).Maximum } } else { $null }
    vpnAdjRange = if ($vpnAdjs.Count) { [ordered]@{ min = ($vpnAdjs | Measure-Object -Minimum).Minimum; max = ($vpnAdjs | Measure-Object -Maximum).Maximum } } else { $null }
    vpnRssKbRange = if ($vpnRss.Count) { [ordered]@{ min = ($vpnRss | Measure-Object -Minimum).Minimum; max = ($vpnRss | Measure-Object -Maximum).Maximum } } else { $null }
    minMemAvailKb = if ($memAvail.Count) { ($memAvail | Measure-Object -Minimum).Minimum } else { $null }
    vpnProcessAliveSamples = $vpnProcessAliveSamples
    tunnelRunningSamples = $tunUp
    statusMissingSamples = $statusMissingSamples
    staleStatusSamples = $staleStatusSamples
    tunnelRunningRatio = if ($evaluableCount -gt 0) { "$tunUp/$evaluableCount ($([math]::Round($tunUp * 100.0 / $evaluableCount, 1))%)" } else { '0/0' }
    appRuntimeEventCount = $rtRecords.Count
    windowRuntimeEventCount = $winEvents.Count
    appKillEvents = $appKillEvents
    appCrashEvents = $appCrashEvents
    appFreezeEvents = $appFreezeEvents
    windowLowMemoryOrResourceKills = $lmkOrResourceKillCount
    batterySocFirst = if ($batteryRows.Count) { $batteryRows[0].code } else { $null }
    batterySocLast = if ($batteryRows.Count) { $batteryRows[-1].code } else { $null }
    appRecordedVpnAdjValues = @($rtAdjs | ForEach-Object { $_.code } | Select-Object -Unique)
    outputDir = $OutputDir
  }
}
