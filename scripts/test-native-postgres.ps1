param(
    [Parameter(Mandatory)] [string] $EvidenceDirectory,
    [string[]] $GoTestArguments = @('-p', '1', '-count=1', '-v', './...')
)

$ErrorActionPreference = 'Stop'
$evidence = (Resolve-Path -LiteralPath $EvidenceDirectory).Path
foreach ($name in @('native-postgres.log','native-initdb.log','native-identity.txt','native-regression.log')) {
    if (Test-Path -LiteralPath (Join-Path $evidence $name)) { throw "Evidence file already exists: $name" }
}
$cluster = New-Item -ItemType Directory -Path (Join-Path ([IO.Path]::GetTempPath()) ('intentguard-pg-' + [guid]::NewGuid().ToString('N')))
$data = Join-Path $cluster.FullName 'data'
$passwordFile = Join-Path $cluster.FullName 'init-password'
$password = [guid]::NewGuid().ToString('N') + [guid]::NewGuid().ToString('N')
$role = 'intentguard_regression'
$log = Join-Path $evidence 'native-postgres.log'
$running = $false
$portProbe = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
$portProbe.Start()
try { $port = $portProbe.LocalEndpoint.Port } finally { $portProbe.Stop() }

$environment = @{}
foreach ($entry in Get-ChildItem Env:) {
    if ($entry.Name -match '^(STRIPE|INTENTGUARD_STRIPE)_' -or $entry.Name -in @('INTENTGUARD_DB_DSN','INTENTGUARD_QUEUE_TEST','INTENTGUARD_PROCESS_RECOVERY','PGPASSWORD')) {
        $environment[$entry.Name] = $entry.Value
        Remove-Item -LiteralPath ('Env:' + $entry.Name)
    }
}

Push-Location (Split-Path -Parent $PSScriptRoot)
try {
    Set-Content -LiteralPath $passwordFile -Value $password -Encoding ascii
    & initdb -D $data -U $role --auth=scram-sha-256 --pwfile=$passwordFile --encoding=UTF8 --locale=C *> (Join-Path $evidence 'native-initdb.log')
    if ($LASTEXITCODE -ne 0) { throw 'Native initdb failed' }
    Remove-Item -LiteralPath $passwordFile
    & pg_ctl -D $data -l $log -o "-h 127.0.0.1 -p $port" -w start
    if ($LASTEXITCODE -ne 0) { throw 'Native PostgreSQL failed to start' }
    $running = $true
    $env:PGPASSWORD = $password
    & createdb -w -h 127.0.0.1 -p $port -U $role intentguard_test
    if ($LASTEXITCODE -ne 0) { throw 'Native test database creation failed' }
    & psql -X -w -qAt -h 127.0.0.1 -p $port -U $role -d intentguard_test -v ON_ERROR_STOP=1 -c 'SELECT version(), inet_server_addr(), inet_server_port(), pg_postmaster_start_time()' > (Join-Path $evidence 'native-identity.txt')
    if ($LASTEXITCODE -ne 0) { throw 'Native PostgreSQL health check failed' }
    $env:INTENTGUARD_DB_DSN = "postgresql://${role}:${password}@127.0.0.1:$port/intentguard_test?sslmode=disable"
    $env:INTENTGUARD_QUEUE_TEST = '1'
    $env:INTENTGUARD_PROCESS_RECOVERY = '1'
    & go test @GoTestArguments *> (Join-Path $evidence 'native-regression.log')
    if ($LASTEXITCODE -ne 0) { throw 'Native PostgreSQL regression failed' }
} finally {
    if ($running) {
        & pg_ctl -D $data -m fast -w stop
        if ($LASTEXITCODE -ne 0) { Write-Warning "Native PostgreSQL still uses $data" }
        else { $running = $false }
    }
    if (Test-Path -LiteralPath $passwordFile) { Remove-Item -LiteralPath $passwordFile }
    if (!$running) {
        $target = (Resolve-Path -LiteralPath $cluster.FullName).Path
        $parent = (Resolve-Path -LiteralPath ([IO.Path]::GetTempPath())).Path.TrimEnd('\')
        if ((Split-Path -Parent $target) -ceq $parent -and (Split-Path -Leaf $target) -match '^intentguard-pg-[a-f0-9]{32}$') {
            Remove-Item -LiteralPath $target -Recurse -Force
        }
    }
    foreach ($name in @('INTENTGUARD_DB_DSN','INTENTGUARD_QUEUE_TEST','INTENTGUARD_PROCESS_RECOVERY','PGPASSWORD')) {
        Remove-Item -LiteralPath ('Env:' + $name) -ErrorAction SilentlyContinue
    }
    foreach ($name in $environment.Keys) { Set-Item -LiteralPath ('Env:' + $name) -Value $environment[$name] }
    Pop-Location
}
