<?php

declare(strict_types=1);

namespace WHMCS\Database {
    final class Capsule
    {
        public static \PDO $db;

        public static function connection(): Connection { return new Connection(); }

        public static function table(string $table): object
        {
            assert($table === 'tblservers');
            return new class {
                public function where(string $column, string $value): self { return $this; }
                public function orderBy(string $column): self { return $this; }
                public function get(): array { return []; }
            };
        }
    }

    final class Connection
    {
        public function select(string $sql, array $bindings): array
        {
            $query = Capsule::$db->prepare($sql);
            $query->execute($bindings);
            return $query->fetchAll(\PDO::FETCH_OBJ);
        }

        public function selectOne(string $sql, array $bindings): ?object
        {
            return $this->select($sql, $bindings)[0] ?? null;
        }
    }
}

namespace {
    use WHMCS\Database\Capsule;
    use WHMCS\UsageBilling\Contracts\Metrics\MetricInterface;

    if (!in_array('sqlite', PDO::getAvailableDrivers(), true)) {
        fwrite(STDERR, "Skipping usage history database tests without PDO SQLite.\n");
        exit;
    }

    define('WHMCS', true);
    require_once dirname(__DIR__) . '/stubs/usage-metrics.php';
    require_once dirname(__DIR__) . '/modules/addons/moddhosting/moddhosting.php';

    $db = Capsule::$db = new PDO('sqlite::memory:');
    $db->exec(<<<'SQL'
        CREATE TABLE tblproducts (id INTEGER PRIMARY KEY, servertype TEXT);
        CREATE TABLE tblhosting (id INTEGER PRIMARY KEY, packageid INTEGER, server INTEGER, domain TEXT COLLATE NOCASE, created_at TEXT, regdate TEXT);
        CREATE TABLE tblserver_tenants (id INTEGER PRIMARY KEY, server_id INTEGER, tenant TEXT COLLATE NOCASE);
        CREATE TABLE tbltenant_stats (
            id INTEGER PRIMARY KEY, tenant_id INTEGER, metric TEXT, type TEXT, value DECIMAL(19, 6), measured_at DECIMAL(18, 6),
            invoice_id INTEGER, created_at TEXT, updated_at TEXT
        );
        INSERT INTO tblproducts VALUES (1, 'moddhosting'), (2, 'cpanel');
        INSERT INTO tblhosting VALUES
            (123, 1, 5, 'site.example', '2026-07-15 00:00:00', '2026-07-15'),
            (124, 1, 6, 'site.example', '2026-07-10 00:00:00', '2026-07-10'),
            (125, 2, 5, 'other.example', '2026-07-10 00:00:00', '2026-07-10');
        INSERT INTO tblserver_tenants VALUES (1, 5, 'site.example'), (2, 6, 'site.example'), (3, 5, 'other.example');
        SQL);

    $insert = $db->prepare('INSERT INTO tbltenant_stats VALUES (NULL, ?, ?, ?, ?, ?, ?, ?, ?)');
    $add = static function (int $tenant, string $metric, int $value, string $measured, string $created, int $invoice = 0, ?string $type = null) use ($insert): void {
        $insert->execute([
            $tenant, $metric, $type ?? MetricInterface::TYPE_PERIOD_MONTH, $value,
            (new DateTimeImmutable($measured . 'T00:00:00Z'))->getTimestamp(),
            $invoice, $created, $created,
        ]);
    };
    $add(1, 'emails_sent', 999, '2026-07-01', '2026-07-07 00:00:00'); // Prior owner.
    $add(1, 'emails_sent', 840, '2026-07-01', '2026-07-16 00:00:00', 11); // Invoiced usage.
    $add(1, 'bandwidth_used', 5368709120, '2026-07-01', '2026-07-17 00:00:00');
    $add(1, 'emails_sent', 30, '2026-08-01', '2026-08-02 00:00:00');
    $add(1, 'emails_sent', 0, '2026-08-01', '2026-08-03 00:00:00');
    $add(1, 'storage_used', 2147483648, '2026-08-01', '2026-08-03 00:00:00');
    $add(1, 'bandwidth_used', 16, '2026-08-01', '2026-08-02 00:00:00');
    $add(1, 'bandwidth_used', 0, '2026-08-01', '2026-08-04 00:00:00');
    $add(1, 'storage_used', 99, '2026-08-04', '2026-08-04 00:00:00', type: 'snapshot');
    $add(1, 'unrelated', 999, '2026-08-01', '2026-08-03 00:00:00');
    $add(1, 'emails_sent', 555, '2026-09-01', '2026-09-01 00:00:00');
    $add(2, 'emails_sent', 333, '2026-08-01', '2026-08-04 00:00:00');
    $add(2, 'bandwidth_used', 333, '2026-08-01', '2026-08-03 00:00:00');
    $add(3, 'emails_sent', 444, '2026-08-01', '2026-08-04 00:00:00');

    $july = new DateTimeImmutable('2026-07-01T00:00:00Z');
    $august = new DateTimeImmutable('2026-08-01T00:00:00Z');
    assert(moddhosting_usage_history(123, $july, $august) === [
        '2026-08' => ['bandwidth_used' => 0, 'storage_used' => 2147483648, 'emails_sent' => 0],
        '2026-07' => ['bandwidth_used' => 5368709120, 'emails_sent' => 840],
    ]);
    assert(moddhosting_usage_history(124, $august, $august) === ['2026-08' => ['emails_sent' => 333, 'bandwidth_used' => 333]]);

    $_SERVER['REQUEST_METHOD'] = 'GET';
    $_GET = ['page' => 'usage', 'id' => 'whmcs-123', 'from' => '2026-07', 'to' => '2026-08'];
    $vars = ['modulelink' => 'addonmodules.php?module=moddhosting'];
    ob_start();
    moddhosting_output($vars);
    $denied = ob_get_clean();
    assert(str_contains($denied, 'Administrator access required'));
    assert(!str_contains($denied, 'Usage history for'));

    $_SESSION['adminid'] = 1;
    ob_start();
    moddhosting_output($vars);
    $page = ob_get_clean();
    assert(str_contains($page, 'name="page" value="usage"'));
    assert(str_contains($page, 'name="from" class="form-control" value="2026-07"'));
    assert(str_contains($page, 'Bandwidth Used</th>'));
    assert(str_contains($page, 'August 2026</th><td>0</td><td><span title="2,147,483,648 bytes">2.00 GiB</span></td><td>0 bytes</td>'));
    assert(str_contains($page, 'July 2026</th><td>840</td><td>—</td><td><span title="5,368,709,120 bytes">5.00 GiB</span></td>'));
    assert(!str_contains($page, 'September 2026'));

    $_GET['from'] = '2026-09';
    ob_start();
    moddhosting_output($vars);
    assert(str_contains(ob_get_clean(), 'The start month must be on or before the end month.'));
    $_GET['id'] = 'whmcs-125';
    $_GET['from'] = '2026-07';
    ob_start();
    moddhosting_output($vars);
    assert(str_contains(ob_get_clean(), 'Modd Hosting service not found.'));

    require_once dirname(__DIR__) . '/modules/addons/moddhosting/lib/account-info.php';
    $add(1, 'bandwidth_used', 536870912, '2026-08-01', '2026-08-05 00:00:00');
    $add(2, 'bandwidth_used', 999, '2026-08-01', '2026-08-03 00:00:00');
    $add(1, 'bandwidth_used', 0, '2026-09-01', '2026-08-31 16:00:00');
    assert(moddhosting_account_usage(123, new DateTimeImmutable('2026-08-30T20:00:00Z')) === [
        'storageUsedBytes' => 2147483648,
        'bandwidthUsedBytes' => 536870912,
        'bandwidthMonth' => '2026-08',
        'emailsSent' => 0,
    ]);
    assert(moddhosting_account_usage(123, new DateTimeImmutable('2026-08-31T17:00:00Z')) === [
        'storageUsedBytes' => 2147483648,
        'bandwidthUsedBytes' => 0,
        'bandwidthMonth' => '2026-09',
        'emailsSent' => 0,
    ]);

    $db->exec("INSERT INTO tblhosting VALUES (126, 1, 5, 'SITE.EXAMPLE', '2026-08-03 00:00:00', '2026-08-03')");
    assert(moddhosting_usage_history(123, $july, $august) === []);
    assert(moddhosting_account_usage(123, new DateTimeImmutable('2026-08-30T20:00:00Z')) === [
        'storageUsedBytes' => null,
        'bandwidthUsedBytes' => null,
        'bandwidthMonth' => null,
        'emailsSent' => null,
    ]);
}
