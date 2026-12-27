import { useState, type ReactNode } from 'react';
import { api } from '../api';
import { DataTable, type Column } from '../components/DataTable';
import { MemChart, UsageChart } from '../components/charts';
import { Badge, Card, ErrorLine, Kpi, Skeleton } from '../components/ui';
import { attentionReason, containerStatus, fmtBytes, reclaimableImages, sumSize, unusedVolumes } from '../format';
import { usePoll, type Poll } from '../hooks';
import type { Container, HistoryMetric, Image, StatsResponse, SystemInfo, Volume } from '../types';
import { useContainerMenu } from './Containers';

interface Props {
  system?: SystemInfo;
  containers: Poll<Container[]>;
  images: Poll<Image[]>;
  volumes: Poll<Volume[]>;
  stats: Poll<StatsResponse>;
  go: (tab: string, filter?: string) => void;
}

/** Chart ranges in hours; 0 is the live view. */
const HISTORY_RANGES: [hours: number, label: string][] = [
  [24, '24 hours'],
  [168, '7 days'],
];

function RangePicker({ live, value, onChange, label }: { live: string; value: number; onChange: (hours: number) => void; label: string }) {
  return (
    <div className="ranges" role="group" aria-label={label}>
      {[[0, live] as const, ...HISTORY_RANGES].map(([hours, text]) => (
        <button key={hours} type="button" className="chip" aria-pressed={value === hours} onClick={() => onChange(hours)}>
          {text}
        </button>
      ))}
    </div>
  );
}

/** The saved history of the containers that peaked highest. Give it a key per range, so a new range starts fresh. */
function HistoryChart({ hours, metric }: { hours: number; metric: HistoryMetric }) {
  const { data, error } = usePoll(() => api.statsHistory(hours, metric), 60_000);
  return (
    <>
      {error && <ErrorLine>Couldn’t load the history: {error}</ErrorLine>}
      {!data ? (
        !error && <Skeleton height={240} />
      ) : data.series.length === 0 ? (
        <p className="muted center chart-empty">No history yet. The chart fills in as samples arrive.</p>
      ) : (
        <UsageChart series={data.series} metric={metric} stepSec={data.step_sec} />
      )}
    </>
  );
}

const historySub = (hours: number, what: string) =>
  `Highest five by ${what}, removed ones included, ${hours > 24 ? '30' : '5'}-minute averages`;

export function OverviewPage({ system, containers, images, volumes, stats, go }: Props) {
  const { menu, viewers } = useContainerMenu(containers.refresh);
  const [cpuHours, setCpuHours] = useState(0);
  const [memHours, setMemHours] = useState(0);
  const cs = containers.data ?? [];
  const running = cs.filter((c) => c.state === 'running').length;
  const stopped = cs.filter((c) => c.state === 'exited' || c.state === 'dead' || c.state === 'created').length;
  const attention = cs.filter((c) => attentionReason(c));
  const imgs = images.data ?? [];
  const vols = volumes.data ?? [];
  const unusedImgs = reclaimableImages(imgs);
  const unusedVols = unusedVolumes(vols);
  const reclaim = sumSize(unusedImgs) + sumSize(unusedVols);
  const v = (ready: unknown, node: ReactNode) => (ready ? node : '—');

  const attentionCols: Column<Container>[] = [
    { key: 'name', label: 'Container', sort: (c) => c.name, render: (c) => <span className="key">{c.name}</span> },
    {
      key: 'status',
      label: 'Status',
      render: (c) => {
        const [tone, text] = containerStatus(c);
        return <Badge tone={tone}>{text}</Badge>;
      },
    },
    { key: 'issue', label: 'Issue', render: (c) => attentionReason(c) },
  ];

  return (
    <>
      <div className="kpis">
        <Kpi
          label="Running containers"
          value={v(containers.data, running)}
          sub={containers.data && `of ${cs.length} · ${stopped} stopped`}
          onClick={() => go('containers', 'running')}
        />
        <Kpi
          label="Need attention"
          value={v(containers.data, attention.length)}
          sub="restarting, unhealthy or crashed"
          alert={attention.length > 0}
          onClick={() => go('containers', 'attention')}
        />
        <Kpi
          label="Images on disk"
          value={v(images.data, fmtBytes(sumSize(imgs)))}
          sub={images.data && `${imgs.length} images · ${unusedImgs.length} unused`}
          onClick={() => go('images')}
        />
        <Kpi
          label="Volumes"
          value={v(volumes.data, fmtBytes(sumSize(vols)))}
          sub={volumes.data && `${vols.length} volumes · ${unusedVols.length} unused`}
          onClick={() => go('volumes')}
        />
        <Kpi label="Reclaimable" value={v(images.data && volumes.data, fmtBytes(reclaim))} sub="unused images + volumes" onClick={() => go('images', 'unused')} />
        <Kpi
          label="Host"
          value={system ? `${system.cpus} CPU` : '—'}
          sub={system && `${fmtBytes(system.mem_total)} RAM · Engine ${system.server_version}`}
        />
      </div>

      <div className="grid">
        <Card
          id="cpu-card"
          title="CPU"
          sub={cpuHours ? `${historySub(cpuHours, 'peak CPU')}, % of one core` : `Busiest five containers, % of one core, sampled every ${stats.data?.interval_sec ?? 5} s`}
          actions={<RangePicker live="1 hour" value={cpuHours} onChange={setCpuHours} label="CPU time range" />}
        >
          {cpuHours > 0 ? (
            <HistoryChart key={cpuHours} hours={cpuHours} metric="cpu" />
          ) : (
            <>
              {stats.error && <ErrorLine>Couldn’t load stats: {stats.error}</ErrorLine>}
              {!stats.data ? (
                <Skeleton height={240} />
              ) : stats.data.series.length === 0 ? (
                <p className="muted center chart-empty">No running containers yet. The chart fills in as samples arrive.</p>
              ) : (
                <UsageChart series={stats.data.series} metric="cpu" />
              )}
            </>
          )}
        </Card>
        <Card
          id="mem-card"
          title="Memory"
          sub={memHours ? historySub(memHours, 'peak memory') : 'Running containers against their limit; red at 85% of the limit or more'}
          actions={<RangePicker live="Now" value={memHours} onChange={setMemHours} label="Memory time range" />}
        >
          {memHours > 0 ? (
            <HistoryChart key={memHours} hours={memHours} metric="mem" />
          ) : !containers.data ? (
            <Skeleton height={240} />
          ) : (
            <MemChart containers={cs} hostMem={system?.mem_total ?? 0} />
          )}
        </Card>
      </div>

      <Card id="attention-card" title="Needs attention" sub="Restarting, unhealthy, crashed, out of memory, or near the memory limit">
        {containers.error && <ErrorLine>Couldn’t load containers: {containers.error}</ErrorLine>}
        {!containers.data ? (
          <Skeleton height={120} />
        ) : (
          <DataTable
            rows={attention}
            rowKey={(c) => c.id}
            columns={attentionCols}
            empty="All containers look healthy."
            actions={menu}
            actionsLabel={(c) => `Actions for ${c.name}`}
          />
        )}
      </Card>
      {viewers}
    </>
  );
}
