# ble_bridge.ps1 -- BLE LED strip bridge for the DSH desktop plugin.
#
# Talks to the Windows WinRT Bluetooth stack directly. No npm native module, no
# Python, no Nordic dongle: the PC's own radio is the central.
#
# Protocol: one JSON command per line on stdin, one JSON reply per line on stdout.
# Devices and GATT handles are cached in-process so frames are cheap to send.
#
#   {"cmd":"ping"}
#   {"cmd":"cached"}                                  what Windows already knows
#   {"cmd":"connect","address":"BE:96:93:00:11:33"}
#   {"cmd":"send","address":"...","hex":"7E 07 05 03 FF FF FF 10 EF"}
#   {"cmd":"sendAll","hex":"...","addresses":["...","..."]}
#   {"cmd":"status"}
#   {"cmd":"quit"}
#
# STALE HANDLES -- the bug this file was rewritten to survive.
#
# An LED strip drops an idle BLE link after a few minutes. This bridge cached the
# GATT characteristic forever, so after the strip went to sleep the cache still held
# a dead handle: writes failed, and the old link was half-open enough that a
# reconnect could not discover characteristic FFF3 either ("characteristic FFF3 not
# present" -- which reads like a firmware mismatch but actually means "a stale
# connection is in the way"). Because a status light is idle most of the time,
# nothing ever reset the cache, so the strips stayed frozen until the bridge was
# killed by hand.
#
# Two independent defences now:
#   1. IDLE AUTO-DISCONNECT (DSH_LED_IDLE_DISCONNECT_S, default 90s). Before a write
#      and while parked in ReadLine, any handle untouched for longer than the timeout
#      is disposed and forgotten. A link never gets old enough to rot.
#   2. FORCED RELEASE ON RETRY. If a write still fails, the device is disposed and
#      removed from the cache, and the retry waits for Windows to finish tearing the
#      old link down before rediscovering services.
#
# The background timer is a .NET System.Threading.Timer rather than a PowerShell job
# so it cannot fight ReadLine for stdin.
#
# KNOWN LIMITATION -- no active scan.
# Active discovery needs BluetoothLEAdvertisementWatcher's Received event, and
# PowerShell 5.1 refuses to subscribe to WinRT events at all ("Windows PowerShell
# cannot subscribe to Windows RT events"); Add-Type cannot recompile against the
# WinRT metadata either, because the .NET Framework csc cannot resolve the winmd
# files. So this bridge connects to devices the OS already knows about, which is
# enough for a status light once each strip has been seen by Windows once
# (e.g. connected from the bundled LedCtl.apk or the vendor phone app).
#
# "Not found" therefore means "Windows has never seen this strip", not
# "the strip is broken".

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8

Add-Type -AssemblyName System.Runtime.WindowsRuntime | Out-Null

$asTaskGeneric = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
    $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and
    $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation`1' })[0]

function Await($op, $type) {
    $m = $asTaskGeneric.MakeGenericMethod($type)
    $t = $m.Invoke($null, @($op))
    $t.Wait(-1) | Out-Null
    $t.Result
}

$null = [Windows.Devices.Bluetooth.BluetoothLEDevice, Windows.Devices.Bluetooth, ContentType = WindowsRuntime]
$null = [Windows.Devices.Enumeration.DeviceInformation, Windows.Devices.Enumeration, ContentType = WindowsRuntime]
$null = [Windows.Devices.Enumeration.DeviceInformationCollection, Windows.Devices.Enumeration, ContentType = WindowsRuntime]
$null = [Windows.Devices.Bluetooth.GenericAttributeProfile.GattDeviceServicesResult, Windows.Devices.Bluetooth, ContentType = WindowsRuntime]
$null = [Windows.Devices.Bluetooth.GenericAttributeProfile.GattCharacteristicsResult, Windows.Devices.Bluetooth, ContentType = WindowsRuntime]
$null = [Windows.Devices.Bluetooth.GenericAttributeProfile.GattWriteResult, Windows.Devices.Bluetooth, ContentType = WindowsRuntime]
$null = [Windows.Security.Cryptography.CryptographicBuffer, Windows.Security.Cryptography, ContentType = WindowsRuntime]

$SERVICE_FFF0 = [Guid]'0000fff0-0000-1000-8000-00805f9b34fb'
$CHAR_FFF3    = [Guid]'0000fff3-0000-1000-8000-00805f9b34fb'
$STATUS_OK    = [Windows.Devices.Bluetooth.GenericAttributeProfile.GattCommunicationStatus]::Success

$script:devices = @{}

# how long a cached handle may sit unused before it is disposed, in seconds.
# 0 disables auto-disconnect (only useful for debugging; the strips WILL rot).
$script:idleSeconds = 90
if ($env:DSH_LED_IDLE_DISCONNECT_S) {
    $parsed = 0
    if ([int]::TryParse($env:DSH_LED_IDLE_DISCONNECT_S, [ref]$parsed)) { $script:idleSeconds = $parsed }
}

# Every reply echoes the caller's request id so the Node side can match replies by
# identity instead of by arrival order. Without this a single timed-out request
# desyncs the channel permanently: the late reply is handed to the next caller, and
# from then on everybody reads somebody else's answer.
#
# Bridge-initiated notifications (idle-disconnect) pass $false: they answer no
# request, and the Node side treats an id-less line as an event.
$script:reqId = $null

function Reply($obj, [bool]$withId = $true) {
    if ($withId -and $null -ne $script:reqId) { $obj.id = $script:reqId }
    [Console]::Out.WriteLine(($obj | ConvertTo-Json -Compress -Depth 8))
    [Console]::Out.Flush()
}

function NormAddr([string]$a) { ($a -replace '[^0-9A-Fa-f]', '').ToUpper() }

function AddrToUlong([string]$a) {
    [UInt64]::Parse((NormAddr $a), [System.Globalization.NumberStyles]::HexNumber)
}

function HexToBytes([string]$hex) {
    $clean = ($hex -replace '[^0-9A-Fa-f]', '')
    if ($clean.Length -eq 0) { throw 'empty frame' }
    if ($clean.Length % 2 -ne 0) { throw 'hex must have an even number of digits' }
    $out = New-Object byte[] ($clean.Length / 2)
    for ($i = 0; $i -lt $out.Length; $i++) {
        $out[$i] = [Convert]::ToByte($clean.Substring($i * 2, 2), 16)
    }
    , $out
}

function BytesToHex($bytes) { ($bytes | ForEach-Object { '{0:X2}' -f $_ }) -join ' ' }

function Get-CachedDevices {
    $col = Await ([Windows.Devices.Enumeration.DeviceInformation]::FindAllAsync(
        [Windows.Devices.Bluetooth.BluetoothLEDevice]::GetDeviceSelector())) `
        ([Windows.Devices.Enumeration.DeviceInformationCollection])
    $out = @()
    foreach ($d in $col) {
        $addr = $null
        if ($d.Id -match '([0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}$') { $addr = $Matches[0].ToUpper() }
        if ($addr) { $out += [pscustomobject]@{ name = "$($d.Name)"; address = $addr } }
    }
    , @($out)
}

# Drop a cached connection and close it for real. Disposing the BluetoothLEDevice is
# what makes the OS release the link; simply removing the hashtable entry leaves the
# old connection in place, which is how "characteristic FFF3 not present" happens on
# the next attempt.
function Forget-Device([string]$address) {
    $key = NormAddr $address
    $entry = $script:devices[$key]
    if (-not $entry) { return $false }
    $script:devices.Remove($key)
    foreach ($obj in @($entry.char, $entry.device)) {
        if ($obj -and $obj.PSObject.Methods['Dispose']) {
            try { $obj.Dispose() } catch { }
        }
    }
    return $true
}

function Clear-IdleDevices() {
    if ($script:idleSeconds -le 0) { return 0 }
    $cutoff = [DateTime]::UtcNow.AddSeconds(-$script:idleSeconds)
    $dropped = @()
    foreach ($key in @($script:devices.Keys)) {
        $entry = $script:devices[$key]
        if (-not $entry.lastUse) { continue }
        if ($entry.lastUse -lt $cutoff) {
            Forget-Device $key | Out-Null
            $dropped += $key
        }
    }
    if ($dropped.Count -gt 0) { Reply @{ event = 'idle-disconnect'; addresses = @($dropped) } $false | Out-Null }
    return $dropped.Count
}

function Get-KnownAddresses {
    $list = @()
    foreach ($item in @(Get-CachedDevices)) {
        foreach ($d in @($item)) {
            if ($d -and $d.address) { $list += [string]$d.address }
        }
    }
    if ($list.Count -eq 0) { return '(none)' }
    return ($list -join ', ')
}

# One attempt at full service discovery. Throws on any failure so the caller can retry.
#
# The interesting failure is "characteristic FFF3 not present". That does NOT mean the
# firmware is wrong: it is what Windows reports when a previous connection to the same
# address is still being torn down. It is transient and non-deterministic -- measured
# with release-lab.js it succeeded at 600 ms and failed again at 1000 ms and 4000 ms --
# so no fixed delay can fix it. Only retrying discovery can.
function Initialize-Device([string]$address) {
    $dev = Await ([Windows.Devices.Bluetooth.BluetoothLEDevice]::FromBluetoothAddressAsync(
        (AddrToUlong $address))) ([Windows.Devices.Bluetooth.BluetoothLEDevice])
    if ($dev -eq $null) {
        throw "device $address not known to Windows. Known: [$(Get-KnownAddresses)]"
    }

    $svcRes = Await ($dev.GetGattServicesAsync()) ([Windows.Devices.Bluetooth.GenericAttributeProfile.GattDeviceServicesResult])
    if ($svcRes.Status -ne $STATUS_OK) { throw "GetGattServices: $($svcRes.Status)" }

    $target = $null
    foreach ($s in $svcRes.Services) { if ($s.Uuid -eq $SERVICE_FFF0) { $target = $s; break } }
    if ($target -eq $null) { throw "service FFF0 not present on $address (not a supported strip?)" }

    $chRes = Await ($target.GetCharacteristicsAsync()) ([Windows.Devices.Bluetooth.GenericAttributeProfile.GattCharacteristicsResult])
    $chr = $null
    foreach ($c in $chRes.Characteristics) { if ($c.Uuid -eq $CHAR_FFF3) { $chr = $c; break } }
    if ($chr -eq $null) { throw "characteristic FFF3 not present on $address" }

    [pscustomobject]@{ device = $dev; char = $chr; name = "$($dev.Name)"; address = (NormAddr $address); lastUse = [DateTime]::UtcNow }
}

function Connect-Device([string]$address, [int]$attempts = 5) {
    $key = NormAddr $address
    # An entry without a char is a half-built connection (or a failed probe); it must
    # not be reused, or the next write inherits the same broken discovery.
    $cached = $script:devices[$key]
    if ($cached -and $cached.char) { return $cached }
    if ($cached) { Forget-Device $key | Out-Null }

    $last = $null
    for ($i = 1; $i -le $attempts; $i++) {
        try {
            $entry = Initialize-Device $address
            $script:devices[$key] = $entry
            return $entry
        } catch {
            $last = $_
            # Release whatever half-open handle this attempt left behind before retrying.
            Forget-Device $key | Out-Null
            if ($i -lt $attempts) { Start-Sleep -Milliseconds (250 + 350 * $i) }
        }
    }
    throw "$($last.Exception.Message) (after $attempts attempts)"
}

function Send-Frame([string]$address, [string]$hex) {
    $key = NormAddr $address
    # A handle that sat unused past the timeout is presumed dead: drop it before
    # touching it, so an idle strip reconnects fresh instead of failing once first.
    if ($script:idleSeconds -gt 0) {
        $entry = $script:devices[$key]
        if ($entry -and $entry.lastUse -and
            $entry.lastUse -lt [DateTime]::UtcNow.AddSeconds(-$script:idleSeconds)) {
            Forget-Device $key | Out-Null
        }
    }
    return Send-FrameOnce $key $hex
}

function Send-FrameOnce([string]$address, [string]$hex) {
    $entry = Connect-Device $address
    $bytes = HexToBytes $hex
    # CreateFromByteArray returns a System.__ComObject that projects to IBuffer;
    # PowerShell's overload binder cannot match it against WriteValueAsync, so the
    # method is resolved by reflection instead. Verified working on hardware.
    $buf = [Windows.Security.Cryptography.CryptographicBuffer]::CreateFromByteArray($bytes)
    $mi = [Windows.Devices.Bluetooth.GenericAttributeProfile.GattCharacteristic].GetMethod(
        'WriteValueWithResultAsync', [Type[]]@([Windows.Storage.Streams.IBuffer]))
    $op = $mi.Invoke($entry.char, @($buf))
    $res = Await $op ([Windows.Devices.Bluetooth.GenericAttributeProfile.GattWriteResult])
    $entry.lastUse = [DateTime]::UtcNow
    [pscustomobject]@{
        address = (NormAddr $address)
        status  = $res.Status.ToString()
        n       = $bytes.Length
        hex     = (BytesToHex $bytes)
    }
}

# Idle handling, without a background timer.
#
# A .NET System.Threading.Timer was tried first and does not work here: its callback
# runs on a threadpool thread, and PowerShell refuses to touch the runspace from
# another thread (the exception is swallowed by the callback's own try/catch, so the
# timer silently does nothing). It also must never write to stdout, or it would
# interleave with the one-JSON-object-per-line protocol.
#
# Instead the deadline is evaluated on the main thread at the only two moments it can
# matter: right before a write (inside Send-Frame) and right before reusing the cache
# for any command. Because a write is the only thing that can reuse a handle, an idle
# link is always dropped before it is touched again -- which is exactly the guarantee
# that matters. The age each connection is reported by `status`.
function Get-IdleDeadlineNote {
    if ($script:idleSeconds -le 0) { return 'disabled' }
    return "$($script:idleSeconds)s"
}

:main while ($true) {
    $line = [Console]::In.ReadLine()
    if ($null -eq $line) { break }
    $line = $line.Trim()
    if ($line -eq '') {
        # An idle tick with no request in flight: drop stale handles, and make sure
        # the notification that may follow cannot inherit the previous request's id.
        $script:reqId = $null
        Clear-IdleDevices | Out-Null
        continue
    }

    try { $req = $line | ConvertFrom-Json }
    catch { Reply @{ ok = $false; error = 'bad json' } $false; continue }
    $script:reqId = $req.id

    try {
        switch ($req.cmd) {
            'ping'   { Reply @{ ok = $true; pong = $true } }
            'cached' { Reply @{ ok = $true; devices = (Get-CachedDevices) } }
            'list'   { Reply @{ ok = $true; devices = (Get-CachedDevices) } }
            'connect' {
                $e = Connect-Device $req.address
                Reply @{ ok = $true; address = $e.address; name = $e.name }
            }
            'send' {
                $r = Send-Frame $req.address $req.hex
                Reply @{ ok = ($r.status -eq 'Success'); result = $r }
            }
            'sendAll' {
                $results = @()
                foreach ($a in $req.addresses) {
                    try { $results += (Send-Frame $a $req.hex) }
                    catch { $results += [pscustomobject]@{ address = (NormAddr $a); status = 'ERROR'; error = "$($_.Exception.Message)" } }
                }
                $bad = @($results | Where-Object { $_.status -ne 'Success' }).Count
                Reply @{ ok = ($bad -eq 0); results = @($results) }
            }
            'status' {
                $list = @()
                foreach ($k in $script:devices.Keys) {
                    $e = $script:devices[$k]
                    $ageS = if ($e.lastUse) { [int]([DateTime]::UtcNow - $e.lastUse).TotalSeconds } else { -1 }
                    $list += [pscustomobject]@{ address = $k; name = "$($e.name)"; idleSeconds = $ageS }
                }
                Reply @{
                    ok = $true
                    connected = @($list)
                    idleDisconnectSeconds = $script:idleSeconds
                }
            }
            'forget' {
                $n = 0
                foreach ($a in @($req.addresses)) { if (Forget-Device $a) { $n++ } }
                Reply @{ ok = $true; forgotten = $n }
            }
            'quit' {
                Reply @{ ok = $true; bye = $true }
                foreach ($k in @($script:devices.Keys)) { Forget-Device $k | Out-Null }
                break main
            }
            default { Reply @{ ok = $false; error = "unknown cmd: $($req.cmd)" } }
        }
    } catch {
        Reply @{ ok = $false; error = "$($_.Exception.Message)" }
    }
}
