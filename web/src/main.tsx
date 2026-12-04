import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { App } from './App';
import './styles.css';

// TanStack Query defaults do the rest: polling pauses while the tab is hidden
// and the data is refetched when the window regains focus.
const queryClient = new QueryClient({
  defaultOptions: { queries: { retry: 2 } },
});

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <App />
    </QueryClientProvider>
  </StrictMode>,
);
