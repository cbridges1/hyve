// The console's hand-rolled 24x24 stroke icons.
const PATHS: Record<string, string[]> = {
  overview: ['M3 13h8V3H3zM13 21h8V11h-8zM3 21h8v-6H3zM13 3v6h8V3z'],
  // A seven-spoked wheel, as Kubernetes draws a cluster.
  clusters: ['M12.00 2.20L19.66 5.89L21.55 14.18L16.25 20.83L7.75 20.83L2.45 14.18L4.34 5.89Z', 'M12 12L12.00 5.80M12 12L16.85 8.13M12 12L18.04 13.38M12 12L14.69 17.59M12 12L9.31 17.59M12 12L5.96 13.38M12 12L7.15 8.13'],
  // A ship under sail: Fleet.
  fleet: ['M11 2.5v14', 'M11 3.5 19 15h-8', 'M11 7 5 15h6', 'M2.5 18h19l-2.6 3.5H5.1z'],
  plus: ['M12 5v14M5 12h14'],
  templates: ['M4 3h16a1 1 0 0 1 1 1v16a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1z', 'M3 9h18', 'M9 9v12'],
  resources: ['M12 3 20 7.5v9L12 21 4 16.5v-9Z', 'M4 7.5 12 12l8-4.5M12 12v9'],
  repos: ['M6 3v12', 'M18 9a3 3 0 1 0 0-6 3 3 0 0 0 0 6zM6 21a3 3 0 1 0 0-6 3 3 0 0 0 0 6z', 'M18 9a9 9 0 0 1-9 9'],
  // Three clusters in a set.
  groups: ['M7 5a2.5 2.5 0 1 0 0 5 2.5 2.5 0 0 0 0-5zM17 5a2.5 2.5 0 1 0 0 5 2.5 2.5 0 0 0 0-5zM12 14a2.5 2.5 0 1 0 0 5 2.5 2.5 0 0 0 0-5z', 'M3 4a1 1 0 0 1 1-1h16a1 1 0 0 1 1 1v16a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1z'],
  // A blueprint: a page with a folded corner and lines.
  classes: ['M5 3h10l4 4v14H5z', 'M15 3v4h4', 'M8 12h8M8 16h5'],
  providers: ['M9 2v6M15 2v6M6 8h12v4a6 6 0 0 1-12 0zM12 18v4'],
  users: ['M12 4.5a3.5 3.5 0 1 0 0 7 3.5 3.5 0 0 0 0-7z', 'M4.5 20c0-3.6 3.36-6.5 7.5-6.5s7.5 2.9 7.5 6.5'],
  environments: ['M12 3 21 8 12 13 3 8Z', 'M3 12l9 5 9-5', 'M3 16l9 5 9-5'],
  settings: ['M4 6h9M17 6h3', 'M4 12h3M11 12h9', 'M4 18h11M19 18h1', 'M15 4v4M9 10v4M17 16v4'],
  import: ['M12 3v12', 'M7 10l5 5 5-5', 'M5 21h14'],
  menu: ['M4 6h16M4 12h16M4 18h16'],
  close: ['M6 6l12 12M18 6 6 18'],
  more: ['M6 12a1 1 0 1 1-2 0 1 1 0 0 1 2 0zM13 12a1 1 0 1 1-2 0 1 1 0 0 1 2 0zM20 12a1 1 0 1 1-2 0 1 1 0 0 1 2 0z'],
  expand: ['M15 3h6v6', 'M9 21H3v-6', 'M21 3l-7 7', 'M3 21l7-7'],
  chevronRight: ['M9 6l6 6-6 6'],
  external: ['M14 4h6v6', 'M20 4 10 14', 'M18 14v5a1 1 0 0 1-1 1H5a1 1 0 0 1-1-1V7a1 1 0 0 1 1-1h5'],
  chevronDown: ['M6 9l6 6 6-6'],
  sun: [
    'M12 8a4 4 0 1 0 0 8 4 4 0 0 0 0-8z',
    'M12 2v2M12 20v2M4.93 4.93l1.41 1.41M17.66 17.66l1.41 1.41M2 12h2M20 12h2M4.93 19.07l1.41-1.41M17.66 6.34l1.41-1.41',
  ],
  moon: ['M21 12.8A9 9 0 1 1 11.2 3a7 7 0 0 0 9.8 9.8z'],
  system: ['M4 4h16a1 1 0 0 1 1 1v10a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1V5a1 1 0 0 1 1-1z', 'M8 20h8M12 16v4'],
  terminal: ['M4 17l6-5-6-5', 'M12 19h8'],
  logs: ['M4 6h16M4 10h16M4 14h10M4 18h7'],
  search: ['M11 4a7 7 0 1 0 0 14 7 7 0 0 0 0-14z', 'M21 21l-4.3-4.3'],
  refresh: ['M20 11a8 8 0 0 0-14.9-3.9L3 9', 'M3 4v5h5', 'M4 13a8 8 0 0 0 14.9 3.9L21 15', 'M21 20v-5h-5'],
  download: ['M12 3v12', 'M7 10l5 5 5-5', 'M5 21h14'],
  edit: ['M4 20h4L19 9l-4-4L4 16z', 'M14 6l4 4'],
  trash: ['M4 7h16', 'M10 11v6M14 11v6', 'M6 7l1 13h10l1-13', 'M9 7V4h6v3'],
  columns: ['M4 4h16v16H4z', 'M10 4v16M16 4v16'],
  tag: ['M3 12V4a1 1 0 0 1 1-1h8l9 9-9 9z', 'M8 8h.01'],
}

export function Icon({ name, size = 18, className }: { name: string; size?: number; className?: string }) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={1.75}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      className={className}
    >
      {(PATHS[name] || []).map((d) => (
        <path key={d} d={d} />
      ))}
    </svg>
  )
}
