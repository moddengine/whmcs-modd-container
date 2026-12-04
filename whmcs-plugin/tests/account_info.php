<?php

declare(strict_types=1);

namespace WHMCS\Database {
    final class Capsule
    {
        public static function connection(): never
        {
            throw new \RuntimeException('Usage tables are unavailable.');
        }

        public static function table(string $name): Query
        {
            return new Query($name);
        }
    }

    final class Query
    {
        private array $filters = [];
        private ?string $descending = null;

        public function __construct(private string $name) {}

        public function where(string $field, int|string $value): self
        {
            $this->filters[$field] = $value;
            return $this;
        }

        public function whereNull(string $field): self
        {
            $this->filters[$field] = null;
            return $this;
        }

        public function join(string ...$arguments): self
        {
            $this->name = 'tblservers';
            return $this;
        }

        public function select(string ...$fields): self
        {
            return $this;
        }

        public function orderBy(string $field, string $direction = 'asc'): self
        {
            if ($direction === 'desc') {
                $this->descending = $field;
            }
            return $this;
        }

        public function value(string $field): mixed
        {
            return $this->first()->$field ?? null;
        }

        public function first(): ?object
        {
            return $this->get()[0] ?? null;
        }

        public function get(): array
        {
            $storageMetric = [
                'rel_type' => 'Product',
                'rel_id' => 50,
                'module_type' => 'servers',
                'module' => 'moddhosting',
                'metric' => 'storage_used',
                'deleted_at' => null,
                'included' => '10240.500000',
            ];
            $rows = match ($this->name) {
                'tblhosting' => [
                    ['id' => 7, 'userid' => 18, 'packageid' => 50, 'domain' => 'site.example', 'nextduedate' => '2027-01-15', 'diskusage' => '4', 'disklimit' => '16', 'lastupdate' => '2026-12-03 00:00:00'],
                    ['id' => 9, 'userid' => 18, 'packageid' => 51, 'domain' => 'zero.example', 'nextduedate' => '2027-01-15', 'diskusage' => '0', 'disklimit' => '16', 'lastupdate' => '2026-12-03 00:00:00'],
                    ['id' => 10, 'userid' => 18, 'packageid' => 52, 'domain' => 'missing.example', 'nextduedate' => '2027-01-15', 'diskusage' => '4', 'disklimit' => '16', 'lastupdate' => '2026-12-03 00:00:00'],
                ],
                'tblusage_items' => [
                    ['id' => 1] + $storageMetric,
                    ['id' => 2, 'metric' => 'bandwidth_used'] + $storageMetric,
                    ['id' => 3, 'module' => 'cpanel'] + $storageMetric,
                    ['id' => 4, 'rel_type' => 'Addon'] + $storageMetric,
                    ['id' => 5, 'deleted_at' => '2026-12-02 00:00:00'] + $storageMetric,
                    ['id' => 6, 'rel_id' => 51, 'included' => '0.000000'] + $storageMetric,
                ],
                'tbldomains' => [
                    ['userid' => 18, 'domain' => 'active.example', 'expirydate' => '2027-02-15', 'status' => 'Active'],
                    ['userid' => 18, 'domain' => 'expired.example', 'expirydate' => '2025-03-09', 'status' => 'Expired'],
                    ['userid' => 18, 'domain' => 'cancelled.example', 'expirydate' => '0000-00-00', 'status' => 'Cancelled'],
                    ['userid' => 7, 'domain' => 'unrelated.example', 'expirydate' => '2027-02-15', 'status' => 'Active'],
                ],
                'tblservers' => [],
            };
            $matched = array_filter($rows, function (array $row): bool {
                foreach ($this->filters as $field => $value) {
                    if (!array_key_exists($field, $row) || $row[$field] !== $value) {
                        return false;
                    }
                }
                return true;
            });
            if ($this->descending !== null) {
                $field = $this->descending;
                usort($matched, static fn(array $left, array $right): int => $right[$field] <=> $left[$field]);
            }
            return array_values(array_map(static fn(array $row): object => (object) $row, $matched));
        }
    }
}

namespace {
    define('WHMCS', true);
    require_once dirname(__DIR__) . '/modules/addons/moddhosting/moddhosting.php';
    require_once dirname(__DIR__) . '/modules/addons/moddhosting/lib/account-info.php';

    if (isset($argv[1])) {
        $secret = str_repeat('x', 32);
        $_SERVER['REQUEST_METHOD'] = $argv[1] === 'method' ? 'POST' : 'GET';
        $_GET = ['action' => 'account-info', 'serviceId' => $argv[1] === 'invalid' ? 'no' : '7'];
        unset($_SERVER['HTTP_AUTHORIZATION'], $_SERVER['HTTP_X_MODD_ACCOUNT_AUTH']);
        if ($argv[1] === 'authorization-only') {
            $_SERVER['HTTP_AUTHORIZATION'] = 'Bearer ' . $secret;
        } elseif ($argv[1] !== 'unauthorized') {
            $_SERVER['HTTP_X_MODD_ACCOUNT_AUTH'] = $argv[1] === 'wrong-secret' ? str_repeat('y', 32) : $secret;
        }
        register_shutdown_function(static function (): void {
            echo "\n" . http_response_code();
        });
        moddhosting_clientarea(['accountInfoSecret' => $secret]);
        exit(1);
    }

    assert(moddhosting_account_info(8) === null);
    $account = moddhosting_account_info(7);
    assert($account['service'] === [
        'id' => 7,
        'domain' => 'site.example',
        'nextDueDate' => '2027-01-15',
        'storageUsedBytes' => 4194304,
        'storageLimitBytes' => 10737942528,
        'bandwidthUsedBytes' => null,
        'bandwidthMonth' => null,
        'emailsSent' => null,
        'health' => null,
    ]);
    assert(array_column($account['domains'], 'name') === ['active.example', 'expired.example', 'cancelled.example']);
    assert(array_column($account['domains'], 'status') === ['Active', 'Expired', 'Cancelled']);
    assert(array_column($account['domains'], 'expiryDate') === ['2027-02-15', '2025-03-09', null]);

    $zeroAllowance = moddhosting_account_info(9);
    assert($zeroAllowance['service']['storageUsedBytes'] === 0);
    assert($zeroAllowance['service']['storageLimitBytes'] === 0);
    $missingAllowance = moddhosting_account_info(10);
    assert($missingAllowance['service']['storageUsedBytes'] === 4194304);
    assert($missingAllowance['service']['storageLimitBytes'] === null);

    foreach (['method' => 405, 'unauthorized' => 403, 'wrong-secret' => 403, 'authorization-only' => 403, 'invalid' => 400, 'success' => 200] as $scenario => $expected) {
        $lines = [];
        exec(escapeshellarg(PHP_BINARY) . ' ' . escapeshellarg(__FILE__) . ' ' . escapeshellarg($scenario), $lines, $exitCode);
        assert($exitCode === 0);
        assert((int) ($lines[1] ?? 0) === $expected);
        $body = json_decode($lines[0], true, flags: JSON_THROW_ON_ERROR);
        assert($expected === 200 ? $body === $account : isset($body['error']));
    }
}
