# Dinamometro-Taurus

Software per la gestione del dinamometro LLoyd L5k Taurus

Applicazione Windows per le prove di trazione e lacerazione con il dinamometro Lloyd LR5K e per l’esportazione dei risultati in PDF e CSV.

## Compilazione

Su Windows 11 con Go 1.22 o successivo, esegui dalla cartella del progetto:

```powershell
go build -trimpath -ldflags "-s -w -H=windowsgui" -o LR5K-Taurus-Sages-Rapporti-v15.1.exe .
```

## Posizione carico provino

Seleziona la porta seriale della LR5K e quella del sensore USB. Dopo l’azzeramento di una prova, **Torna a posizione carico provino** usa lo zero confermato dalla LR5K e misura con il sensore USB una discesa di 5 mm rispetto a quel punto. **STOP** interrompe il movimento.

Il tratto utile iniziale è la distanza rilevata dal sensore al primo carico positivo meno 50 mm.

In **RISULTATI TEST**, **APRI REPORT** apre i PDF dalla cartella dei rapporti. **APRI DATI** parte dalla sottocartella `dati` e mostra i risultati e le curve dei CSV in sola lettura.
