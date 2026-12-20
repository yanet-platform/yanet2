import { BranchesDown } from '@gravity-ui/icons';
import type { PageManifest } from '@yanet/core/registry';

export const manifest: PageManifest = {
    id: 'modules/l3b-live',
    route: '/modules/l3b-live',
    section: 'Modules',
    title: 'L3B Live',
    icon: BranchesDown,
    navOrder: 50,
    hideFromNav: !import.meta.env.DEV || !import.meta.env.VITE_L3B_LAB,
    idlePrefetch: false,
    load: () => import('./LivePage'),
};
