<?php

declare(strict_types=1);

namespace WHMCS\UsageBilling\Contracts\Metrics {
    interface ProviderInterface
    {
        /** @return array<string, MetricInterface> */
        public function metrics();

        /** @return array<string, array<string, MetricInterface>> */
        public function usage();

        /** @return array<string, MetricInterface> */
        public function tenantUsage($tenant);
    }

    interface MetricInterface
    {
        public const TYPE_PERIOD_MONTH = 'month';

        public function withUsage(?UsageInterface $usage = null);
        public function usage();
        public function type();
        public function units();
        public function systemName();
    }

    interface UsageInterface
    {
        public function value();
        public function startAt();
        public function endAt();
    }

    interface UnitInterface {}
}

namespace WHMCS\UsageBilling\Metrics {
    use WHMCS\UsageBilling\Contracts\Metrics\MetricInterface;
    use WHMCS\UsageBilling\Contracts\Metrics\UnitInterface;
    use WHMCS\UsageBilling\Contracts\Metrics\UsageInterface;

    final class Metric implements MetricInterface
    {
        public function __construct(
            private string $name,
            string $label,
            private string $type,
            private UnitInterface $units,
            private ?UsageInterface $reading = null,
        ) {}

        public function withUsage(?UsageInterface $usage = null): self
        {
            $metric = clone $this;
            $metric->reading = $usage;
            return $metric;
        }

        public function usage(): ?UsageInterface { return $this->reading; }
        public function type(): string { return $this->type; }
        public function units(): UnitInterface { return $this->units; }
        public function systemName(): string { return $this->name; }
    }

    final class Usage implements UsageInterface
    {
        public function __construct(
            private int|float $value,
            ?int $collectedAt = null,
            private ?int $startAt = null,
            private ?int $endAt = null,
        ) {}

        public function value(): int|float { return $this->value; }
        public function startAt(): ?int { return $this->startAt; }
        public function endAt(): ?int { return $this->endAt; }
    }
}

namespace WHMCS\UsageBilling\Metrics\Units {
    use WHMCS\UsageBilling\Contracts\Metrics\UnitInterface;

    final class WholeNumber implements UnitInterface
    {
        public function __construct(string $name) {}
    }

    final class MegaBytes implements UnitInterface {}
}
