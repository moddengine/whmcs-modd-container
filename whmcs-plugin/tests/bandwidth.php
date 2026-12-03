<?php

declare(strict_types=1);

namespace WHMCS\Database {
    final class Capsule
    {
        public static function connection(): Connection
        {
            return new Connection();
        }
    }

    final class Connection
    {
        /** @var array<int, array{server: int, bwusage: int, lastupdate: string}> */
        public static array $services = [];

        public function transaction(callable $operation): void
        {
            $operation();
        }

        /** @param list<int|string> $bindings */
        public function update(string $query, array $bindings): void
        {
            assert(str_contains($query, 'WHERE server = ? AND id IN ('));
            $count = intdiv(count($bindings) - 2, 3);
            for ($i = 0; $i < $count; ++$i) {
                $id = $bindings[$count * 2 + 2 + $i];
                assert($id === $bindings[$i * 2]);
                if ((self::$services[$id]['server'] ?? null) === $bindings[$count * 2 + 1]) {
                    self::$services[$id]['bwusage'] = $bindings[$i * 2 + 1];
                    self::$services[$id]['lastupdate'] = $bindings[$count * 2];
                }
            }
        }
    }
}

namespace {
    use WHMCS\Database\Connection;

    require_once dirname(__DIR__) . '/modules/servers/moddhosting/lib/bandwidth.php';

    $now = strtotime('2026-12-03T00:00:15Z');
    $snapshot = [
        'date' => '2026-12-03',
        'timezone' => 'UTC',
        'collected_at' => '2026-12-03T00:00:00.123456789Z',
        'services' => [
            ['service_id' => 'whmcs-123', 'month_to_date' => ['upload_bytes' => 9000000, 'download_bytes' => 3145727]],
            ['service_id' => 'whmcs-456', 'month_to_date' => ['download_bytes' => 0]],
            ['service_id' => 'whmcs-789', 'month_to_date' => ['download_bytes' => 0]],
        ],
    ];
    Connection::$services = [
        123 => ['server' => 5, 'bwusage' => 23, 'lastupdate' => ''],
        456 => ['server' => 5, 'bwusage' => 34, 'lastupdate' => ''],
        789 => ['server' => 6, 'bwusage' => 45, 'lastupdate' => ''],
    ];
    moddhosting_import_bandwidth(5, $snapshot, $now);
    assert(Connection::$services[123]['bwusage'] === 2);
    assert(Connection::$services[456]['bwusage'] === 0);
    assert(Connection::$services[789]['bwusage'] === 45);
    assert(Connection::$services[123]['lastupdate'] === date('Y-m-d H:i:s', $now - 15));
    $imported = Connection::$services;
    moddhosting_import_bandwidth(5, $snapshot, $now);
    assert(Connection::$services === $imported);

    try {
        moddhosting_import_bandwidth(5, $snapshot, $now + 600);
        assert(false, 'a stale snapshot must be rejected');
    } catch (UnexpectedValueException) {
        assert(Connection::$services === $imported);
    }
    $yesterday = ['date' => '2026-12-02', 'collected_at' => '2026-12-02T23:59:45Z'] + $snapshot;
    try {
        moddhosting_import_bandwidth(5, $yesterday, $now);
        assert(false, 'a previous day must be rejected even within the freshness window');
    } catch (UnexpectedValueException) {
        assert(Connection::$services === $imported);
    }
    $snapshot['services'][0]['month_to_date']['download_bytes'] = 0;
    $snapshot['services'][1]['month_to_date']['download_bytes'] = -1;
    try {
        moddhosting_import_bandwidth(5, $snapshot, $now);
        assert(false, 'a malformed snapshot must be rejected');
    } catch (UnexpectedValueException) {
        assert(Connection::$services === $imported);
    }
}
