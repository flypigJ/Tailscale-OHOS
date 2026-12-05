#requires -Version 5.1
$ErrorActionPreference = 'Stop'

. (Join-Path $PSScriptRoot 'unplugged-collector-summary.ps1')

function Assert-Equal($Actual, $Expected, [string]$Message) {
  if ($Actual -cne $Expected) {
    throw "$Message (actual='$Actual', expected='$Expected')"
  }
}

$tempRoot = Join-Path ([IO.Path]::GetTempPath()) ('mesharc-collector-test-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Force -Path $tempRoot | Out-Null
try {
  # 1) Dead vpnPid + day-old heartbeat must not count as online.
  $case1Dir = Join-Path $tempRoot 'case1'
  New-Item -ItemType Directory -Force -Path $case1Dir | Out-Null
  $s1 = Join-Path $case1Dir 'samples.ndjson'
  '{"tsMs":100000,"vpnPid":"","state":"Running","tun":true,"hbAgeMs":86400000}' | Set-Content -Encoding UTF8 $s1
  $sum1 = New-MeshArcUnpluggedSummary -SampleFiles @($s1) -OutputDir $case1Dir
  Assert-Equal $sum1.tunnelRunningSamples 0 'Dead PID + stale heartbeat must not count as running'
  Assert-Equal $sum1.tunnelRunningRatio '0/1 (0%)' 'Dead PID must be in evaluable denominator as 0/1'
  Assert-Equal $sum1.staleStatusSamples 1 'Stale status sample must be counted'

  # 2) Live vpnPid + unknown/missing status is separated as statusMissingSamples.
  $case2Dir = Join-Path $tempRoot 'case2'
  New-Item -ItemType Directory -Force -Path $case2Dir | Out-Null
  $s2 = Join-Path $case2Dir 'samples.ndjson'
  '{"tsMs":100000,"vpnPid":"4321","state":"unknown","hbAgeMs":null}' | Set-Content -Encoding UTF8 $s2
  $sum2 = New-MeshArcUnpluggedSummary -SampleFiles @($s2) -OutputDir $case2Dir
  Assert-Equal $sum2.tunnelRunningSamples 0 'Missing status must not count as running'
  Assert-Equal $sum2.statusMissingSamples 1 'Missing status sample must be counted'
  Assert-Equal $sum2.tunnelRunningRatio '0/0' 'Live PID with unreadable status is excluded from ratio denominator'

  # 3) 1 APP_KILLED (LowMemoryKill) + 1 APP_FREEZE (even with legacy kill_reason_AppFreeze) = 1 kill, 1 freeze, 1 LMK.
  $case3Dir = Join-Path $tempRoot 'case3'
  $app3Dir = Join-Path $case3Dir 'app'
  New-Item -ItemType Directory -Force -Path $app3Dir | Out-Null
  $s3 = Join-Path $case3Dir 'samples.ndjson'
  @(
    '{"tsMs":100000,"vpnPid":"100","state":"Running","tun":true,"hbAgeMs":500}',
    '{"tsMs":200000,"vpnPid":"101","state":"Running","tun":true,"hbAgeMs":500}'
  ) | Set-Content -Encoding UTF8 $s3
  @(
    '{"timestampMs":110000,"source":"ui","event":"runtime_process_pid","phase":"runtime","code":42}',
    '{"timestampMs":110000,"source":"ui","event":"system_APP_KILLED","phase":"runtime","code":0}',
    '{"timestampMs":110000,"source":"ui","event":"kill_reason_LowMemoryKill","phase":"runtime","code":0}',
    '{"timestampMs":110000,"source":"ui","event":"system_exit_pid","phase":"runtime","code":42}',
    '{"timestampMs":120000,"source":"ui","event":"runtime_process_pid","phase":"runtime","code":43}',
    '{"timestampMs":120000,"source":"ui","event":"system_APP_FREEZE","phase":"runtime","code":0}',
    '{"timestampMs":120000,"source":"ui","event":"kill_reason_AppFreeze","phase":"runtime","code":0}',
    '{"timestampMs":130000,"source":"ui","event":"session_started","phase":"runtime","code":0}',
    '{"timestampMs":130000,"source":"ui","event":"previous_exit_reason","phase":"runtime","code":7}',
    '{"timestampMs":130000,"source":"ui","event":"previous_exit_pid","phase":"runtime","code":42}'
  ) | Set-Content -Encoding UTF8 (Join-Path $app3Dir 'runtime-ui-0.ndjson')
  $sum3 = New-MeshArcUnpluggedSummary -SampleFiles @($s3) -AppOutDir $app3Dir -OutputDir $case3Dir
  Assert-Equal $sum3.appKillEvents 1 'Only system_APP_KILLED counts as appKillEvents'
  Assert-Equal $sum3.appFreezeEvents 1 'system_APP_FREEZE counts as appFreezeEvents'
  Assert-Equal $sum3.windowLowMemoryOrResourceKills 1 'APP_KILLED LMK + matching previous_exit_pid must not double count'

  # 4) Battery SOC across segments (0 newer than 1) and across ui/vpn must sort chronologically.
  $case4Dir = Join-Path $tempRoot 'case4'
  $app4Dir = Join-Path $case4Dir 'app'
  New-Item -ItemType Directory -Force -Path $app4Dir | Out-Null
  $s4 = Join-Path $case4Dir 'samples.ndjson'
  @(
    '{"tsMs":500,"vpnPid":"100","state":"Running","tun":true,"hbAgeMs":500}',
    '{"tsMs":2500,"vpnPid":"100","state":"Running","tun":true,"hbAgeMs":500}'
  ) | Set-Content -Encoding UTF8 $s4
  '{"timestampMs":2000,"source":"ui","event":"battery_soc","phase":"runtime","code":72}' | Set-Content -Encoding UTF8 (Join-Path $app4Dir 'runtime-ui-0.ndjson')
  '{"timestampMs":1000,"source":"ui","event":"battery_soc","phase":"runtime","code":95}' | Set-Content -Encoding UTF8 (Join-Path $app4Dir 'runtime-ui-1.ndjson')
  '{"timestampMs":1500,"source":"vpn","event":"battery_soc","phase":"runtime","code":80}' | Set-Content -Encoding UTF8 (Join-Path $app4Dir 'runtime-vpn-0.ndjson')
  $sum4 = New-MeshArcUnpluggedSummary -SampleFiles @($s4) -AppOutDir $app4Dir -OutputDir $case4Dir
  Assert-Equal $sum4.batterySocFirst 95 'Battery SOC first must be earliest timestamp across segments'
  Assert-Equal $sum4.batterySocLast 72 'Battery SOC last must be latest timestamp across segments'

  # 5) Privacy & HarmonyOS shell hygiene in device-unplugged-collector.ps1.
  $collectorText = Get-Content -Raw -LiteralPath (Join-Path $PSScriptRoot 'device-unplugged-collector.ps1')
  $probeStart = $collectorText.IndexOf('$probeOnceScript = @''')
  $probeEnd = $collectorText.IndexOf('''@.Replace(''__FILES_DIR__'', $filesDir)')
  if ($probeStart -lt 0 -or $probeEnd -le $probeStart) { throw 'Cannot locate probe-once.sh template' }
  $probeText = $collectorText.Substring($probeStart, $probeEnd - $probeStart)
  if ($probeText -notmatch '"appFg":%s') { throw 'probe-once.sh must emit boolean/null appFg' }
  if ($probeText -match '"fg":') { throw 'probe-once.sh must not emit third-party fg bundle list' }
  if ($probeText -match '\btr\s' -or $probeText -match '\bawk\s') { throw 'probe-once.sh must not use tr or awk' }

  # 6) Kill helper verifies ps -o pid,args, collector.sh, and token before kill.
  $killSnippet = New-CollectorKillShellSnippet -RemoteDir '/data/local/tmp/mesharc-24h' -EchoResult $true
  if ($killSnippet -notmatch 'ps -o pid,args' -or $killSnippet -notmatch 'collector\.sh' -or $killSnippet -notmatch 'TOK' -or $killSnippet -notmatch 'SKIPPED_FOREIGN_PID') {
    throw 'Kill snippet missing cmdline/token verification'
  }
  if ($killSnippet -match '\btr\s' -or $killSnippet -match '\bawk\s') {
    throw 'Kill snippet must not use tr or awk'
  }

  Write-Output '6 unplugged collector checks passed'
} finally {
  if ([IO.Directory]::Exists($tempRoot)) {
    [IO.Directory]::Delete($tempRoot, $true)
  }
}
